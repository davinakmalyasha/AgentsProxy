package telemetry

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	platformauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/response"
	"github.com/davinakmalyasha/agents-proxy/internal/slo"
)

// Handler serves the shared telemetry surface. All routes are SUPERADMIN-only:
// the numbers are aggregate but still operational detail (volumes, revenue).
type Handler struct {
	store  *Store
	logger *slog.Logger
}

// NewHandler builds a telemetry Handler. rdb may be nil.
func NewHandler(pool *pgxpool.Pool, rdb *redis.Client, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{store: NewStore(pool, rdb), logger: logger}
}

// RegisterRoutes mounts /telemetry/* under /api/v1. Guard is superGuard.
func (h *Handler) RegisterRoutes(r chi.Router, guard func(http.Handler) http.Handler) {
	r.With(guard).Method("GET", "/telemetry/overview", http.HandlerFunc(h.overview))
	r.With(guard).Method("GET", "/telemetry/projects/{slug}", http.HandlerFunc(h.detail))
	r.With(guard).Method("GET", "/telemetry/projects/{slug}/requests", http.HandlerFunc(h.requests))
	r.With(guard).Method("GET", "/telemetry/slo", http.HandlerFunc(h.sloReport))
}

func (h *Handler) requireSuper(w http.ResponseWriter, r *http.Request) bool {
	if actor, ok := platformauth.ActorFrom(r.Context()); !ok || actor.Type != "user" || actor.Role != "SUPERADMIN" {
		response.Forbidden(w, "Forbidden: SUPERADMIN required")
		return false
	}
	return true
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
	if !h.requireSuper(w, r) {
		return
	}
	ov, err := h.store.Overview(r.Context())
	if err != nil {
		h.logger.Error("telemetry overview", "error", err)
		response.Internal(w)
		return
	}
	response.OK(w, ov, "Telemetry overview retrieved")
}

func (h *Handler) detail(w http.ResponseWriter, r *http.Request) {
	if !h.requireSuper(w, r) {
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		response.BadRequest(w, "Invalid project")
		return
	}
	days := 30
	if raw := strings.TrimSpace(r.URL.Query().Get("days")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			days = v
		}
	}
	d, err := h.store.Detail(r.Context(), slug, days)
	if err != nil {
		response.NotFound(w, "Project not found")
		return
	}
	response.OK(w, d, "Telemetry detail retrieved")
}

// sloReport exposes the proxy SLO histograms from the same Redis the proxy
// middleware flushes to. Agency /api/v1 traffic IS classified there now
// (project "dfd-agency"), so ?project=dfd-agency shows back-office latency.
// Page views never reach the backend — visitor analytics belong to Vercel
// Analytics / the visit beacon, not this endpoint.
func (h *Handler) sloReport(w http.ResponseWriter, r *http.Request) {
	if !h.requireSuper(w, r) {
		return
	}
	if h.store.rdb == nil {
		response.Fail(w, http.StatusServiceUnavailable, "telemetry store unavailable", "SLO_UNAVAILABLE")
		return
	}
	slo.EnsureConfigured(h.store.rdb, "slo")
	window := 60
	if raw := strings.TrimSpace(r.URL.Query().Get("window")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			window = v
		}
	}
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	rep, err := slo.BuildReport(ctx, window, project)
	if err != nil {
		h.logger.Warn("telemetry slo", "error", err)
		response.Fail(w, http.StatusServiceUnavailable, "telemetry store unavailable", "SLO_UNAVAILABLE")
		return
	}
	response.OK(w, rep, "Latency report retrieved")
}

// requests is the per-project request log: the live in-process tail merged
// with durable 5xx samples from telemetry_events. The live tail is
// per-instance by construction (serverless instances do not share memory),
// so the payload says which rows are live vs stored.
func (h *Handler) requests(w http.ResponseWriter, r *http.Request) {
	if !h.requireSuper(w, r) {
		return
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	if slug == "" {
		response.BadRequest(w, "Invalid project")
		return
	}
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			limit = v
		}
	}
	samples, err := h.store.RecentRequests(r.Context(), slug, limit)
	if err != nil {
		h.logger.Error("telemetry requests", "error", err)
		response.Internal(w)
		return
	}
	response.OK(w, map[string]any{
		"samples": samples,
		"note":    "live rows come from this instance's tail; stored rows are durable 5xx samples (90 days).",
	}, "Request log retrieved")
}
