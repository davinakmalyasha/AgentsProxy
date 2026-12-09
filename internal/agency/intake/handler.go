package intake

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	platformauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	ratelimit "github.com/davinakmalyasha/agents-proxy/internal/agency/ratelimit"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/response"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/worker"
)

// Handler serves public intake routes.
type Handler struct {
	store  *Store
	pool   *pgxpool.Pool
	logger *slog.Logger
	// turnstileSecret enables Cloudflare Turnstile verification on
	// POST /leads (empty = checks dark; honeypot/timing/idempotency
	// still apply). Wired by the router from TURNSTILE_SECRET_KEY.
	turnstileSecret string
	// turnstileEndpoint is the siteverify URL; tests override it with
	// an httptest server while keeping the real verifier.
	turnstileEndpoint string
	// verifyTurnstile defaults to the real siteverify client; tests may
	// swap it for a scripted verifier.
	verifyTurnstile turnstileVerifier
}

// NewHandler builds an intake handler.
func NewHandler(store *Store, pool *pgxpool.Pool, logger *slog.Logger) *Handler {
	h := &Handler{store: store, pool: pool, logger: logger, turnstileEndpoint: defaultTurnstileEndpoint}
	h.verifyTurnstile = func(ctx context.Context, secret, token, remoteIP string) (turnstileResponse, error) {
		return verifyTurnstileAt(ctx, h.turnstileEndpoint, secret, token, remoteIP)
	}
	return h
}

// WithTurnstileSecret sets the Cloudflare Turnstile server secret
// (empty disables verification).
func (h *Handler) WithTurnstileSecret(secret string) *Handler {
	h.turnstileSecret = strings.TrimSpace(secret)
	return h
}

// RegisterRoutes mounts public intake chi routes (mounted under /api/v1).
// Leads are open (WhatsApp/custom inquiries); web orders require a session.
func (h *Handler) RegisterRoutes(r chi.Router, formLimiter *ratelimit.RateLimiter, orderGuard func(http.Handler) http.Handler) {
	r.With(formLimiter.Limit).Post("/leads", h.createLead)
	r.With(formLimiter.Limit, orderGuard).Post("/orders", h.createOrder)
}

// ---------------------------------------------------------------------------
// Leads & orders
// ---------------------------------------------------------------------------

func (h *Handler) createLead(w http.ResponseWriter, r *http.Request) {
	var req CreateLeadRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if fields := req.validate(); len(fields) > 0 {
		response.ValidationError(w, "Invalid lead", fields)
		return
	}
	key := idempotencyKey(r)
	if key != "" && !validIdempotencyKey(key) {
		response.Fail(w, http.StatusBadRequest, "Invalid lead",
			map[string]any{"fields": map[string]string{"idempotencyKey": "Idempotency-Key must be 8-128 characters"}})
		return
	}
	// Bot trap before any spend (Turnstile call or DB write): fake a
	// success so bots cannot tell they were caught. The log carries the
	// reason only — never the submitted fields.
	if bot, reason := isBotTrap(req, time.Now().UnixMilli()); bot {
		h.logger.WarnContext(r.Context(), "lead bot trap", "reason", reason)
		response.Created(w, &Lead{
			Name:     strings.TrimSpace(req.Name),
			Whatsapp: strings.TrimSpace(req.Whatsapp),
		}, "Lead received")
		return
	}
	if h.turnstileSecret != "" {
		token := strings.TrimSpace(req.TurnstileToken)
		if token == "" {
			response.Fail(w, http.StatusBadRequest, "Invalid lead",
				map[string]any{"fields": map[string]string{"turnstileToken": "Verification required"}})
			return
		}
		verify := h.verifyTurnstile
		if verify == nil {
			verify = func(ctx context.Context, secret, tok, remoteIP string) (turnstileResponse, error) {
				return verifyTurnstileAt(ctx, h.turnstileEndpoint, secret, tok, remoteIP)
			}
		}
		res, err := verify(r.Context(), h.turnstileSecret, token, remoteIP(r))
		if err != nil {
			// Fail closed: retryable 503 rather than admitting an
			// unverified submission during a Cloudflare outage.
			h.logger.WarnContext(r.Context(), "turnstile verify failed", "error", err)
			response.Fail(w, http.StatusServiceUnavailable, "Verification unavailable, please retry", "TURNSTILE_UNAVAILABLE")
			return
		}
		if !res.Success || (res.Action != "" && res.Action != "lead") {
			response.Fail(w, http.StatusForbidden, "Verification failed", "TURNSTILE_FAILED")
			return
		}
	}
	lead, err := h.store.CreateLead(r.Context(), req, key)
	if errors.Is(err, ErrLeadIdempotencyConflict) {
		response.Conflict(w, "conflict: idempotency key already used with different payload")
		return
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "create lead failed", "error", err)
		response.Internal(w)
		return
	}
	if lead.IsDuplicate {
		response.OK(w, lead, "Lead already received")
		return
	}
	h.logger.InfoContext(r.Context(), "new lead", "id", lead.ID)
	worker.Emit(r.Context(), h.pool, "lead.created", "lead", itoa64(lead.ID), lead)
	response.Created(w, lead, "Lead received")
}

// isBotTrap reports whether a submission trips the honeypot or the
// min-time trap, with the log reason ("honeypot" or "too_fast"). The
// timing check ignores timestamps more than 5 minutes in the future
// (client clock skew) — those submissions still insert.
func isBotTrap(req CreateLeadRequest, nowMs int64) (bool, string) {
	if req.Website != "" {
		return true, "honeypot"
	}
	if req.StartedAt != nil && *req.StartedAt > 0 {
		started := *req.StartedAt
		if started-nowMs <= 5*60*1000 && nowMs-started < 1500 {
			return true, "too_fast"
		}
	}
	return false, ""
}

// remoteIP extracts the host part of RemoteAddr for Turnstile's remoteip.
func remoteIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return strings.Trim(r.RemoteAddr, "[]")
}

func (h *Handler) createOrder(w http.ResponseWriter, r *http.Request) {
	actor, ok := platformauth.ActorFrom(r.Context())
	if !ok || actor.Type != "user" {
		response.Unauthorized(w, "Sign in to place an order")
		return
	}
	var req CreateOrderRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if fields := req.validate(); len(fields) > 0 {
		response.ValidationError(w, "Invalid order", fields)
		return
	}
	order, err := h.store.CreateOrder(r.Context(), req, idempotencyKey(r), &actor.UserID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			response.ValidationError(w, "Package not found", map[string]string{"packageId": "unknown package"})
			return
		}
		h.logger.ErrorContext(r.Context(), "create order failed", "error", err)
		response.Internal(w)
		return
	}
	if order.IsDuplicate {
		response.OK(w, order, "Order already received")
		return
	}
	h.logger.InfoContext(r.Context(), "new order", "id", order.ID, "amount", order.TotalAmount)
	worker.Emit(r.Context(), h.pool, "order.created", "order", order.ID, order)
	response.Created(w, order, "Order created")
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// idempotencyKey reads the standard Idempotency-Key header first and keeps the
// legacy X-Idempotency-Key fallback used by older clients.
func idempotencyKey(r *http.Request) string {
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		return key
	}
	return strings.TrimSpace(r.Header.Get("X-Idempotency-Key"))
}

// validIdempotencyKey bounds a caller key to 8-128 chars after trimming
// (mirrors emailledger.ValidIdempotencyKey). Leads validate it; orders
// keep their legacy accept-any-key behaviour.
func validIdempotencyKey(key string) bool {
	n := len(strings.TrimSpace(key))
	return n >= 8 && n <= 128
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		response.BadRequest(w, "Invalid JSON body")
		return false
	}
	return true
}
