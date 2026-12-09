package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	agencyauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/emailledger"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/jsonarg"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/response"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/revalidate"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/worker"
)

// Notifier delivers outbound email (the agency's only automated channel).
type Notifier interface {
	SendEmail(ctx context.Context, to, subject, html string) error
}

// Handler serves the agent API.
type Handler struct {
	store    *Store
	pool     *pgxpool.Pool
	logger   *slog.Logger
	notifier Notifier
	// ledger dedupes+caps EmailSend via the same mcp_email_sends table
	// as the MCP email_send tool. Nil when pool is nil (no-DB tests),
	// which keeps the legacy direct-send behavior.
	ledger emailledger.Ledger
	// emailDailyCap is the per-API-key sent-per-UTC-day budget for
	// EmailSend (0 disables). The router wires it from
	// MCP_EMAIL_DAILY_CAP (config default 100).
	emailDailyCap int
	// revalidator busts the DFDWebsite frontend cache after successful
	// project/article mutations. Nil/disabled is a no-op.
	revalidator *revalidate.Client
}

// NewHandler builds an agent handler.
func NewHandler(store *Store, pool *pgxpool.Pool, logger *slog.Logger, notifier Notifier) *Handler {
	h := &Handler{store: store, pool: pool, logger: logger, notifier: notifier}
	if pool != nil {
		h.ledger = &emailledger.PG{Pool: pool}
	}
	return h
}

// WithEmailDailyCap sets the per-key daily email cap (0 disables).
func (h *Handler) WithEmailDailyCap(n int) *Handler {
	h.emailDailyCap = n
	return h
}

// WithRevalidator sets the frontend cache revalidator (nil disables).
func (h *Handler) WithRevalidator(c *revalidate.Client) *Handler {
	h.revalidator = c
	return h
}

// bustRevalidate busts frontend cache tags synchronously post-commit
// (see revalidate.Bust for the serverless rationale); failures are
// logged there and never fail the mutation.
func (h *Handler) bustRevalidate(ctx context.Context, tags ...string) {
	revalidate.Bust(ctx, h.revalidator, h.logger, tags...)
}

// RegisterRoutes mounts every agent chi route (mounted under /api/v1/agent).
func (h *Handler) RegisterRoutes(r chi.Router) {
	r.Get("/health", h.health)

	r.Get("/leads", h.listLeads)
	r.Get("/leads/{id}", h.getLead)
	r.Patch("/leads/{id}", h.updateLead)

	r.Get("/orders", h.listOrders)
	r.Get("/orders/{id}", h.getOrder)
	r.Get("/orders/{orderId}/milestones", h.listMilestones)
	r.Post("/orders/{orderId}/milestones", h.createMilestone)
	r.Patch("/milestones/{id}", h.updateMilestone)
	r.Post("/orders/{orderId}/notes", h.createNote)
	r.Patch("/notes/{id}", h.updateNote)
	r.Post("/orders/{orderId}/activities", h.createActivity)

	r.Get("/requests", h.listRequests)
	r.Get("/requests/{id}", h.getRequest)
	r.Patch("/requests/{id}", h.updateRequest)

	r.Get("/projects", h.listProjects)
	r.Get("/projects/{id}", h.getProject)
	r.Patch("/projects/{id}", h.updateProject)

	r.Get("/articles", h.listArticles)
	r.Post("/articles", h.createArticle)
	r.Patch("/articles/{id}", h.updateArticle)
}

// EmailSend is mounted separately with an explicit comms:send guard.
func (h *Handler) EmailSend(w http.ResponseWriter, r *http.Request) {
	h.emailSend(w, r)
}

func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	response.OK(w, map[string]any{"status": "ok", "channel": "agent"}, "Agent API ready")
}

// ---------------------------------------------------------------------------
// Leads
// ---------------------------------------------------------------------------

func (h *Handler) listLeads(w http.ResponseWriter, r *http.Request) {
	limit, offset := pagination(r)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	leads, err := h.store.ListLeads(r.Context(), status, limit, offset)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	response.OK(w, leads, "Leads retrieved")
}

func (h *Handler) getLead(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	lead, err := h.store.GetLead(r.Context(), id)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	response.OK(w, lead, "Lead retrieved")
}

func (h *Handler) updateLead(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req UpdateLeadRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	lead, err := h.store.UpdateLead(r.Context(), id, req)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	response.OK(w, lead, "Lead updated")
}

// ---------------------------------------------------------------------------
// Orders
// ---------------------------------------------------------------------------

func (h *Handler) listOrders(w http.ResponseWriter, r *http.Request) {
	limit, offset := pagination(r)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	orders, err := h.store.ListOrders(r.Context(), status, limit, offset)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	response.OK(w, orders, "Orders retrieved")
}

func (h *Handler) getOrder(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	order, err := h.store.GetOrder(r.Context(), id)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	response.OK(w, order, "Order retrieved")
}

// ---------------------------------------------------------------------------
// Milestones
// ---------------------------------------------------------------------------

func (h *Handler) listMilestones(w http.ResponseWriter, r *http.Request) {
	orderID := strings.TrimSpace(r.PathValue("orderId"))
	milestones, err := h.store.ListMilestones(r.Context(), orderID)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	response.OK(w, milestones, "Milestones retrieved")
}

func (h *Handler) createMilestone(w http.ResponseWriter, r *http.Request) {
	orderID := strings.TrimSpace(r.PathValue("orderId"))
	var req CreateMilestoneRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		response.ValidationError(w, "title is required", map[string]string{"title": "required"})
		return
	}
	milestone, err := h.store.CreateMilestone(r.Context(), orderID, req)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	worker.Emit(r.Context(), h.pool, "milestone.created", "order", orderID, milestone)
	response.Created(w, milestone, "Milestone created")
}

func (h *Handler) updateMilestone(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req UpdateMilestoneRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	milestone, err := h.store.UpdateMilestone(r.Context(), id, req)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	worker.Emit(r.Context(), h.pool, "milestone.updated", "milestone", itoa64(milestone.ID), milestone)
	response.OK(w, milestone, "Milestone updated")
}

// ---------------------------------------------------------------------------
// Notes
// ---------------------------------------------------------------------------

func (h *Handler) createNote(w http.ResponseWriter, r *http.Request) {
	orderID := strings.TrimSpace(r.PathValue("orderId"))
	var req CreateNoteRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Content) == "" {
		response.ValidationError(w, "content is required", map[string]string{"content": "required"})
		return
	}
	note, err := h.store.CreateNote(r.Context(), orderID, req)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	worker.Emit(r.Context(), h.pool, "note.created", "order", orderID, note)
	response.Created(w, note, "Note created")
}

func (h *Handler) updateNote(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req UpdateNoteRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Content == nil || strings.TrimSpace(*req.Content) == "" {
		response.ValidationError(w, "content is required", map[string]string{"content": "required"})
		return
	}
	note, err := h.store.UpdateNote(r.Context(), id, req)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	worker.Emit(r.Context(), h.pool, "note.updated", "note", itoa64(note.ID), note)
	response.OK(w, note, "Note updated")
}

// ---------------------------------------------------------------------------
// Activities
// ---------------------------------------------------------------------------

func (h *Handler) createActivity(w http.ResponseWriter, r *http.Request) {
	orderID := strings.TrimSpace(r.PathValue("orderId"))
	var req CreateActivityRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Type) == "" || strings.TrimSpace(req.Message) == "" {
		response.ValidationError(w, "type and message are required", map[string]string{
			"type": "required", "message": "required",
		})
		return
	}
	activity, err := h.store.CreateActivity(r.Context(), orderID, req)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	worker.Emit(r.Context(), h.pool, "activity.created", "order", orderID, activity)
	response.Created(w, activity, "Activity recorded")
}

// ---------------------------------------------------------------------------
// Requests
// ---------------------------------------------------------------------------

func (h *Handler) listRequests(w http.ResponseWriter, r *http.Request) {
	limit, offset := pagination(r)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	requests, err := h.store.ListRequests(r.Context(), status, limit, offset)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	response.OK(w, requests, "Requests retrieved")
}

func (h *Handler) getRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	request, err := h.store.GetRequest(r.Context(), id)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	response.OK(w, request, "Request retrieved")
}

func (h *Handler) updateRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req UpdateRequestRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	request, err := h.store.UpdateRequest(r.Context(), id, req)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	worker.Emit(r.Context(), h.pool, "request.updated", "request", itoa64(request.ID), request)
	response.OK(w, request, "Request updated")
}

// ---------------------------------------------------------------------------
// Projects
// ---------------------------------------------------------------------------

func (h *Handler) listProjects(w http.ResponseWriter, r *http.Request) {
	limit, offset := pagination(r)
	projects, err := h.store.ListProjects(r.Context(), limit, offset)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	response.OK(w, projects, "Projects retrieved")
}

func (h *Handler) getProject(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	project, err := h.store.GetProject(r.Context(), id)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	response.OK(w, project, "Project retrieved")
}

func (h *Handler) updateProject(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req UpdateProjectRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	project, err := h.store.UpdateProject(r.Context(), id, req)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	worker.Emit(r.Context(), h.pool, "project.updated", "project", itoa64(project.ID), project)
	h.bustRevalidate(r.Context(), revalidate.TagProjects, revalidate.ProjectTag(project.Slug))
	response.OK(w, project, "Project updated")
}

// ---------------------------------------------------------------------------
// Articles
// ---------------------------------------------------------------------------

func (h *Handler) listArticles(w http.ResponseWriter, r *http.Request) {
	limit, offset := pagination(r)
	includeUnpublished := strings.EqualFold(r.URL.Query().Get("includeUnpublished"), "true")
	articles, err := h.store.ListArticles(r.Context(), includeUnpublished, limit, offset)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	response.OK(w, articles, "Articles retrieved")
}

func (h *Handler) createArticle(w http.ResponseWriter, r *http.Request) {
	var req CreateArticleRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Slug) == "" || strings.TrimSpace(req.Content) == "" {
		response.ValidationError(w, "title, slug and content are required", map[string]string{
			"title": "required", "slug": "required", "content": "required",
		})
		return
	}
	article, err := h.store.CreateArticle(r.Context(), req)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	worker.Emit(r.Context(), h.pool, "article.created", "article", itoa64(article.ID), article)
	h.bustRevalidate(r.Context(), revalidate.TagArticles, revalidate.ArticleTag(article.Slug))
	response.Created(w, article, "Article created")
}

func (h *Handler) updateArticle(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req UpdateArticleRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	// On a slug rename the old detail page must be busted too; capture
	// the old slug before the update (it is gone afterwards).
	var oldSlug string
	if h.revalidator.Enabled() && req.Slug != nil {
		if old, err := h.store.GetArticle(r.Context(), id); err == nil {
			oldSlug = old.Slug
		}
	}
	article, err := h.store.UpdateArticle(r.Context(), id, req)
	if err != nil {
		writeStoreError(w, h.logger, err)
		return
	}
	worker.Emit(r.Context(), h.pool, "article.updated", "article", itoa64(article.ID), article)
	h.bustRevalidate(r.Context(), revalidate.TagArticles, revalidate.ArticleTag(article.Slug), revalidate.ArticleTag(oldSlug))
	response.OK(w, article, "Article updated")
}

// ---------------------------------------------------------------------------
// Email (comms)
// ---------------------------------------------------------------------------

func (h *Handler) emailSend(w http.ResponseWriter, r *http.Request) {
	var req EmailSendRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.To) == "" || strings.TrimSpace(req.Subject) == "" || strings.TrimSpace(req.HTML) == "" {
		response.ValidationError(w, "to, subject and html are required", map[string]string{
			"to": "required", "subject": "required", "html": "required",
		})
		return
	}
	// Idempotency-Key mirrors the MCP email_send idempotencyKey: same
	// key + same payload replays without resending. Optional; legacy
	// callers without the header send on every call (still recorded
	// under a random key hash when a ledger is wired, for the cap).
	idem := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idem != "" && !emailledger.ValidIdempotencyKey(idem) {
		response.BadRequest(w, "Invalid Idempotency-Key: must be 8-128 characters")
		return
	}
	// Checked before reserving so a pending row is never created for a
	// sender that cannot send.
	if h.notifier == nil {
		response.Fail(w, http.StatusServiceUnavailable, "Email delivery is not configured", "NOT_CONFIGURED")
		return
	}

	haveReservation := false
	var reservationID int64
	if h.ledger != nil {
		actor, _ := agencyauth.ActorFrom(r.Context())
		keyHash := emailledger.KeyHash(idem)
		if idem == "" {
			randomHash, err := emailledger.RandomKeyHash()
			if err != nil {
				h.logger.ErrorContext(r.Context(), "email key hash failed", "error", err)
				response.Internal(w)
				return
			}
			keyHash = randomHash
		}
		reservation, err := h.ledger.Reserve(r.Context(), emailledger.Request{
			APIKeyID:    actor.APIKeyID,
			KeyHash:     keyHash,
			PayloadHash: emailledger.PayloadHash(req.To, req.Subject, req.HTML),
			Recipient:   strings.TrimSpace(req.To),
			DailyCap:    h.emailDailyCap,
		})
		if err != nil {
			h.logger.ErrorContext(r.Context(), "email ledger reserve failed", "error", err)
			response.Internal(w)
			return
		}
		switch reservation.Outcome {
		case emailledger.OutcomeDuplicate:
			dupTo := reservation.Recipient
			if dupTo == "" {
				dupTo = req.To
			}
			response.OK(w, map[string]any{"to": dupTo, "accepted": true, "duplicate": true}, "Email accepted")
			return
		case emailledger.OutcomeConflict:
			response.Conflict(w, "conflict: idempotency key already used with different payload")
			return
		case emailledger.OutcomeInProgress:
			response.Fail(w, http.StatusConflict, "send in progress, retry shortly", "EMAIL_IN_PROGRESS")
			return
		case emailledger.OutcomeCapExceeded:
			response.TooManyRequests(w, "daily email limit reached for this api key")
			return
		case emailledger.OutcomeReserved:
			haveReservation = true
			reservationID = reservation.ID
		default:
			h.logger.ErrorContext(r.Context(), "email ledger unknown reservation outcome", "outcome", reservation.Outcome.String())
			response.Internal(w)
			return
		}
	}

	// Detached marking: losing the sent/failed stamp to a client
	// disconnect would turn a delivered mail into a reclaimable
	// pending row (duplicate on retry). A failed Mark after a
	// successful send is logged in mark but never reported as failure.
	mark := func(status string) {
		if !haveReservation {
			return
		}
		mctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		if err := h.ledger.Mark(mctx, reservationID, status); err != nil {
			h.logger.WarnContext(r.Context(), "email ledger mark failed", "status", status, "error", err)
		}
	}
	if err := h.notifier.SendEmail(r.Context(), req.To, req.Subject, req.HTML); err != nil {
		mark(emailledger.StatusFailed)
		h.logger.ErrorContext(r.Context(), "email send failed", "error", err, "to", maskRecipient(req.To))
		response.Fail(w, http.StatusBadGateway, "Email delivery failed", "DELIVERY_FAILED")
		return
	}
	mark(emailledger.StatusSent)
	response.OK(w, map[string]any{"to": req.To, "accepted": true}, "Email accepted")
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func maskRecipient(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 4 {
		return "***"
	}
	return "***" + s[len(s)-4:]
}

func pagination(r *http.Request) (limit, offset int) {
	limit = 50
	offset = 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			limit = v
		}
	}
	if limit > 200 {
		limit = 200
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 && v <= 1_000_000 {
			offset = v
		}
	}
	return limit, offset
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := strings.TrimSpace(r.PathValue("id"))
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(w, "Invalid id")
		return 0, false
	}
	return id, true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	// MaxBytesReader fails closed on overflow; LimitReader truncated
	// silently and could unmarshal a valid prefix of an oversized body.
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		response.BadRequest(w, "Invalid JSON body")
		return false
	}
	return true
}

func writeStoreError(w http.ResponseWriter, logger *slog.Logger, err error) {
	var badJSON *jsonarg.InvalidError
	if errors.As(err, &badJSON) {
		response.ValidationError(w, "Invalid "+badJSON.Field, map[string]string{"format": "must be valid JSON"})
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgerrcode.UniqueViolation:
			response.Conflict(w, "Resource already exists")
			return
		case pgerrcode.ForeignKeyViolation:
			response.ValidationError(w, "Related resource does not exist", map[string]string{"reference": "invalid"})
			return
		case pgerrcode.CheckViolation, pgerrcode.InvalidTextRepresentation, pgerrcode.NotNullViolation:
			// Never echo pgErr.Message: it names columns, constraints and
			// the failing value, which is schema disclosure.
			logger.Warn("agent validation rejected", "code", pgErr.Code, "constraint", pgErr.ConstraintName)
			response.ValidationError(w, "Invalid value", map[string]string{"value": "invalid"})
			return
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		response.NotFound(w, "Resource not found")
		return
	}
	logger.Error("agent store error", "error", err)
	response.Internal(w)
}
