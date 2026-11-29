package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/middleware"
)

// ReportJobs runs deferred report builds (migration 064) and serves the
// capability link.
//
// The agent tool enqueues large exports and returns
// /v1/reports/jobs/{id}.xlsx; a pg_cron tick posts to Build with the
// internal worker token; the link answers 409 while pending and 302s to
// a fresh /v1/reports/{token} download once the file exists.
type ReportJobs struct {
	// Pool is the runtime pool: FetchReportData runs under the tenant
	// GUC and MintReportToken uses the 053 definer.
	Pool *pgxpool.Pool
	// PlatformPool executes the report_worker definers. It needs no
	// table grant on report_jobs (which is FORCE RLS); the definers own
	// the cross-tenant claim/complete/fail transitions.
	PlatformPool *pgxpool.Pool
	// Token authenticates the pg_cron worker. Empty disables the
	// endpoint (503) — a missing secret must never leave it open.
	Token string
}

type reportJobClaim struct {
	id       string
	tenant   string
	from, to string
	kind     string
	attempts int
}

// Build claims ONE pending job and builds it. Called by pg_cron via
// pg_net with the X-Report-Worker-Token header.
func (h *ReportJobs) Build(w http.ResponseWriter, r *http.Request) {
	if h.Token == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "report worker disabled")
		return
	}
	got := strings.TrimSpace(r.Header.Get("X-Report-Worker-Token"))
	// Hash both sides: ConstantTimeCompare returns immediately on a
	// length mismatch, which leaks the token length to a timing probe.
	gotSum := sha256.Sum256([]byte(got))
	wantSum := sha256.Sum256([]byte(h.Token))
	if subtle.ConstantTimeCompare(gotSum[:], wantSum[:]) != 1 {
		writeJSONError(w, http.StatusUnauthorized, "invalid worker token")
		return
	}

	var c reportJobClaim
	err := h.PlatformPool.QueryRow(r.Context(),
		`SELECT id::text, tenant_id, from_date::text, to_date::text, kind, attempts
		   FROM private.report_job_claim()`).
		Scan(&c.id, &c.tenant, &c.from, &c.to, &c.kind, &c.attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusOK, map[string]int{"claimed": 0})
		return
	}
	if err != nil {
		slog.Error("report job claim", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "claim failed")
		return
	}

	objectKey, filename, size, buildErr := h.build(r.Context(), c)
	if buildErr != nil {
		h.fail(r.Context(), c, buildErr)
		slog.Warn("report job build failed", "job", middleware.Fingerprint(c.id), "attempt", c.attempts, "err", buildErr)
		writeJSON(w, http.StatusOK, map[string]any{"claimed": 1, "built": 0})
		return
	}
	var completed bool
	completionCtx, completionCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	err = h.PlatformPool.QueryRow(completionCtx,
		`SELECT private.report_job_complete($1::uuid, $2, $3, $4)`,
		c.id, objectKey, filename, size).Scan(&completed)
	completionCancel()
	if err != nil || !completed {
		completionErr := err
		if completionErr == nil {
			completionErr = errors.New("report job expired or claim was lost before completion")
			// A false result is definitive: no done row references this
			// object, so remove it instead of leaving an untracked file.
			deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
			deleteErr := agentstools.ReportStorage.Delete(deleteCtx, c.tenant, objectKey)
			cancel()
			if deleteErr != nil {
				slog.Error("report job object cleanup", "job", middleware.Fingerprint(c.id), "err", deleteErr)
			}
		}
		// Do not issue a follow-up fail write here: without a claim token it
		// could overwrite a newer worker's claim after the reaper ran. An
		// unexpired working row is retried by the normal stale-claim reaper.
		slog.Error("report job complete", "job", middleware.Fingerprint(c.id), "err", completionErr)
		writeJSONError(w, http.StatusInternalServerError, "report completion failed")
		return
	}
	// Piggyback best-effort object reclamation on the build worker. Vercel has
	// no long-lived sweeper; this keeps expired manifests from accumulating
	// whenever jobs are active. Storage lifecycle policy remains the backstop.
	purgeCtx, purgeCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
	if _, err := agentstools.PurgeExpiredReports(purgeCtx, h.Pool); err != nil {
		slog.Warn("report purge after build", "err", err)
	}
	purgeCancel()
	writeJSON(w, http.StatusOK, map[string]any{"claimed": 1, "built": 1})
}

// build runs the export pipeline with the worker's own budget: it runs
// outside the agent turn, so it may take longer than TurnTimeout.
func (h *ReportJobs) build(ctx context.Context, c reportJobClaim) (objectKey, filename string, size int, err error) {
	bctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	data, err := agentstools.FetchReportData(bctx, h.Pool, c.tenant, c.from, c.to)
	if err != nil {
		return "", "", 0, err
	}
	f, err := agentstools.BuildReportWorkbook(data, c.tenant, c.from, c.to)
	if err != nil {
		return "", "", 0, err
	}
	raw, err := agentstools.WriteWorkbook(f)
	if err != nil {
		return "", "", 0, err
	}
	name, err := agentstools.ReportFilename(c.from, c.to, c.kind)
	if err != nil {
		return "", "", 0, err
	}
	key, err := agentstools.SaveReport(bctx, c.tenant, name, raw)
	if err != nil {
		return "", "", 0, err
	}
	// Give the deferred-job object a manifest that outlives download tickets.
	// Its absolute lifetime matches the job-link window; the sweeper will not
	// delete it after the first 10-minute ticket expires.
	if err := agentstools.MintReportObject(bctx, h.Pool, c.tenant, key, len(raw), 7*24*time.Hour); err != nil {
		deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		_ = agentstools.ReportStorage.Delete(deleteCtx, c.tenant, key)
		cancel()
		return "", "", 0, fmt.Errorf("report object manifest: %w", err)
	}
	return key, name, len(raw), nil
}

// fail ladders a failed build: three attempts, then dead (same shape as
// reminders).
func (h *ReportJobs) fail(ctx context.Context, c reportJobClaim, buildErr error) {
	status := "pending"
	if c.attempts >= 3 {
		status = "dead"
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := h.PlatformPool.Exec(writeCtx,
		`SELECT private.report_job_fail($1::uuid, $2, $3)`,
		c.id, status, buildErr.Error()); err != nil {
		slog.Error("report job fail", "job", middleware.Fingerprint(c.id), "err", err)
	}
}

// Get serves the capability link: 409 while pending/working, 302 to a
// fresh download ticket when done, 410 when the build died. The random
// UUID is the secret, matching the /v1/reports/{token} model; no
// session is involved.
func (h *ReportJobs) Get(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(chi.URLParam(r, "id"), ".xlsx")
	if _, err := uuid.Parse(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid id")
		return
	}

	var tenant, status, objectKey, filename, errMsg string
	var size int
	var expiresAt pgtype.Timestamptz
	err := h.Pool.QueryRow(r.Context(),
		`SELECT tenant_id, status, object_key, filename, size_bytes, error, expires_at
		   FROM private.report_job_get($1::uuid)`, id).
		Scan(&tenant, &status, &objectKey, &filename, &size, &errMsg, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "laporan tidak dikenal")
		return
	}
	if err != nil {
		slog.Error("report job lookup", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal")
		return
	}

	if expiresAt.Valid && time.Now().After(expiresAt.Time) {
		writeJSONError(w, http.StatusGone, "link laporan sudah kedaluwarsa")
		return
	}
	switch status {
	case "pending", "working":
		w.Header().Set("Cache-Control", "private, no-store")
		writeJSON(w, http.StatusConflict, map[string]string{"status": status})
	case "done":
		manifestExpiry := time.Now().Add(10 * time.Minute)
		if expiresAt.Valid {
			manifestExpiry = expiresAt.Time
		}
		token, err := agentstools.MintReportTokenUntil(r.Context(), h.Pool, tenant, objectKey, size, manifestExpiry)
		if err != nil {
			slog.Error("report job mint", "job", middleware.Fingerprint(id), "err", err)
			writeJSONError(w, http.StatusInternalServerError, "internal")
			return
		}
		http.Redirect(w, r, "/v1/reports/"+url.PathEscape(token)+".xlsx", http.StatusFound)
	default: // error, dead
		writeJSONError(w, http.StatusGone, "laporan gagal dibuat — minta ulang ke asisten")
	}
}
