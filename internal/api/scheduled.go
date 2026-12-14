package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/davinakmalyasha/agents-proxy/internal/tenanthealth"
)

// Scheduled runs token-guarded internal jobs registered by project
// features (features.Feature.Scheduled), driven by pg_cron via
// pg_net: POST /v1/internal/scheduled/{slug}/{name} with the
// X-Scheduled-Worker-Token header. This mirrors ReportJobs.Build
// (internal/report worker) but is generic over projects: the job
// body lives in the project's feature, the platform owns only the
// token gate + tenant validation.
//
// Tenant = slug by construction: project tenants are keyed so
// tenant_id == slug and db_schema == project_<slug> (enforced by
// RequireProject for HTTP; re-validated here via LookupTenantInfo
// before any work runs). Empty token disables the whole surface
// (503) — a missing secret must never leave it open.
type Scheduled struct {
	// Pool is the tenant-lookup querier (only LookupTenantInfo runs
	// through it — the job itself gets Deps.Pool).
	Pool        records.Querier
	Deps        features.BuilderDeps
	Token       string
	BadProjects map[string]bool
}

func (h *Scheduled) Run(w http.ResponseWriter, r *http.Request) {
	if h.Token == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "scheduled worker disabled")
		return
	}
	got := strings.TrimSpace(r.Header.Get("X-Scheduled-Worker-Token"))
	// Hash both sides: ConstantTimeCompare returns immediately on a
	// length mismatch, which leaks the token length to a timing probe.
	gotSum := sha256.Sum256([]byte(got))
	wantSum := sha256.Sum256([]byte(h.Token))
	if subtle.ConstantTimeCompare(gotSum[:], wantSum[:]) != 1 {
		writeJSONError(w, http.StatusUnauthorized, "invalid worker token")
		return
	}
	slug := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "slug")))
	name := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "name")))
	if slug == "" || name == "" || !features.ValidProjectSlug(slug) {
		writeJSONError(w, http.StatusNotFound, "unknown scheduled job")
		return
	}
	if h.BadProjects[slug] {
		writeJSONError(w, http.StatusServiceUnavailable, "project configuration unavailable")
		return
	}
	var feature *features.Feature
	for _, f := range features.ProjectFeatures(slug) {
		if f.Name == name && f.Scheduled != nil {
			ff := f
			feature = &ff
			break
		}
	}
	if feature == nil {
		writeJSONError(w, http.StatusNotFound, "unknown scheduled job")
		return
	}
	tenantID := slug
	if q, _ := tenanthealth.Check(tenantID); q {
		writeJSONError(w, http.StatusServiceUnavailable, "tenant unavailable")
		return
	}
	info, err := records.LookupTenantInfo(r.Context(), h.Pool, tenantID)
	if err != nil {
		slog.Error("scheduled: tenant lookup failed", "project", slug, "job", name, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	if !info.Active {
		writeJSONError(w, http.StatusServiceUnavailable, "tenant unavailable")
		return
	}
	if info.Schema != features.ProjectSchema(slug) {
		writeJSONError(w, http.StatusForbidden, "tenant schema mismatch")
		return
	}
	if !slices.Contains(info.Features, name) {
		writeJSONError(w, http.StatusForbidden, "feature not enabled")
		return
	}
	// Factory invoked only after every fence passes: construction
	// must never run for quarantined/inactive/mismatched tenants.
	job := feature.Scheduled(h.Deps)
	// Detached from the HTTP request: pg_net is fire-and-forget, and
	// a client disconnect must not abort a half-claimed batch.
	// 120s stays inside the pg_net 150s tick timeout (ops SQL).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 120*time.Second)
	defer cancel()
	summary, err := job(ctx, tenantID)
	if err != nil {
		slog.Error("scheduled job failed", "project", slug, "job", name, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	if summary == nil {
		summary = map[string]any{"ok": true}
	}
	writeJSON(w, http.StatusOK, summary)
}
