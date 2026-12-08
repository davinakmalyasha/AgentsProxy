package client

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	platformauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/docs"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/response"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/worker"
)

// Notifier receives client portal events. Email is the only automated
// channel; failures are logged, never swallowed silently.
type Notifier interface {
	SendEmail(ctx context.Context, to, subject, html string) error
}

// Handler serves the client portal.
type Handler struct {
	store       *Store
	docs        *docs.Store
	pool        *pgxpool.Pool
	logger      *slog.Logger
	notifier    Notifier
	frontendURL string
}

// NewHandler builds a client handler.
func NewHandler(store *Store, docStore *docs.Store, pool *pgxpool.Pool, logger *slog.Logger, notifier Notifier, frontendURL string) *Handler {
	return &Handler{store: store, docs: docStore, pool: pool, logger: logger, notifier: notifier, frontendURL: frontendURL}
}

// RegisterRoutes mounts client chi routes (mounted under /api/v1/client).
// Access is cookie auth; clientGuard allows CLIENT, SUPERADMIN, EDITOR.
func (h *Handler) RegisterRoutes(r chi.Router, guard func(http.Handler) http.Handler, adminGuard func(http.Handler) http.Handler) {
	r.With(guard).Get("/orders", h.myOrders)
	r.With(guard).Get("/orders/{id}/invoice", h.downloadInvoice)
	r.With(guard).Get("/orders/{id}/contract", h.downloadContract)
	r.With(guard).Get("/orders/{id}/welcome", h.downloadWelcome)
	r.With(guard).Get("/orders/{id}/milestones", h.milestones)
	r.With(guard).Post("/orders/{id}/milestones/{milestoneId}/view", h.viewMilestone)
	r.With(guard).Post("/orders/{id}/milestones/{milestoneId}/decide", h.decideMilestone)
	r.With(guard).Get("/requests", h.myRequests)
	r.With(guard).Post("/requests", h.createRequest)
	r.With(guard).Post("/feedback", h.feedback)
	r.With(adminGuard).Get("/admin/requests", h.adminRequests)
	r.With(adminGuard).Patch("/admin/requests/{id}", h.decideRequest)
}

func (h *Handler) actor(r *http.Request) (platformauth.Actor, bool) {
	return platformauth.ActorFrom(r.Context())
}

func (h *Handler) myOrders(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.actor(r)
	if !ok || actor.Type != "user" {
		response.Unauthorized(w, "Unauthorized")
		return
	}
	orders, err := h.store.ListMyOrders(r.Context(), actor.UserID, actor.Role)
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	response.OK(w, orders, "Orders retrieved")
}

func (h *Handler) milestones(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.actor(r)
	if !ok || actor.Type != "user" {
		response.Unauthorized(w, "Unauthorized")
		return
	}
	orderID := strings.TrimSpace(r.PathValue("id"))
	allowed, err := h.store.OwnsOrder(r.Context(), actor.UserID, actor.Role, orderID)
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	if !allowed {
		response.Forbidden(w, "Forbidden")
		return
	}
	milestones, err := h.store.ListMilestones(r.Context(), orderID, actor.UserID)
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	response.OK(w, milestones, "Milestones retrieved")
}

func (h *Handler) viewMilestone(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.actor(r)
	if !ok || actor.Type != "user" {
		response.Unauthorized(w, "Unauthorized")
		return
	}
	orderID := strings.TrimSpace(r.PathValue("id"))
	milestoneID, good := pathInt64(w, r, "milestoneId")
	if !good {
		return
	}
	allowed, err := h.store.OwnsOrder(r.Context(), actor.UserID, actor.Role, orderID)
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	if !allowed {
		response.Forbidden(w, "Forbidden")
		return
	}
	if err := h.store.MarkViewed(r.Context(), orderID, milestoneID, actor.UserID); err != nil {
		writeErr(w, h.logger, err)
		return
	}
	response.OK(w, nil, "Viewed")
}

func (h *Handler) decideMilestone(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.actor(r)
	if !ok || actor.Type != "user" {
		response.Unauthorized(w, "Unauthorized")
		return
	}
	orderID := strings.TrimSpace(r.PathValue("id"))
	milestoneID, good := pathInt64(w, r, "milestoneId")
	if !good {
		return
	}
	allowed, err := h.store.OwnsOrder(r.Context(), actor.UserID, actor.Role, orderID)
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	if !allowed {
		response.Forbidden(w, "Forbidden")
		return
	}
	var body struct {
		Action string  `json:"action"`
		Note   *string `json:"note"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Action != "APPROVE" && body.Action != "REQUEST_REVISION" {
		response.ValidationError(w, "Invalid action", map[string]string{"action": "must be APPROVE or REQUEST_REVISION"})
		return
	}
	note := ""
	if body.Note != nil {
		note = *body.Note
	}
	result, err := h.store.DecideMilestone(r.Context(), milestoneID, actor.UserID, body.Action, note, orderID)
	if err != nil {
		if se, ok := err.(*statusError); ok {
			response.Fail(w, se.code, se.message, "DECIDE_FAILED")
			return
		}
		writeErr(w, h.logger, err)
		return
	}
	worker.Emit(r.Context(), h.pool, "milestone.decided", "order", orderID, result)
	if h.notifier != nil {
		if email, err := h.store.OrderClientEmail(r.Context(), orderID); err == nil && email != "" {
			subject := "Milestone decision recorded — " + strings.ToLower(body.Action)
			html := "<p>Your milestone decision (" + strings.ToLower(body.Action) + ") was recorded for order " + orderID + ".</p>"
			if err := h.notifier.SendEmail(r.Context(), email, subject, html); err != nil {
				h.logger.WarnContext(r.Context(), "milestone decision email failed", "error", err)
			}
		} else if err != nil {
			h.logger.WarnContext(r.Context(), "milestone decision email lookup failed", "error", err)
		}
	}
	response.OK(w, result, "Decision recorded")
}

func (h *Handler) myRequests(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.actor(r)
	if !ok || actor.Type != "user" {
		response.Unauthorized(w, "Unauthorized")
		return
	}
	requests, err := h.store.ListMyRequests(r.Context(), actor.UserID)
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	response.OK(w, requests, "Requests retrieved")
}

func (h *Handler) createRequest(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.actor(r)
	if !ok || actor.Type != "user" {
		response.Unauthorized(w, "Unauthorized")
		return
	}
	var body struct {
		OrderID *string `json:"orderId"`
		Type    *string `json:"type"`
		Title   string  `json:"title"`
		Body    string  `json:"body"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	reqType := "GENERAL"
	if body.Type != nil && *body.Type != "" {
		reqType = strings.ToUpper(strings.TrimSpace(*body.Type))
	}
	switch reqType {
	case "ACCESS", "FILE", "MEETING", "REVISION", "GENERAL":
	default:
		response.ValidationError(w, "Invalid type", map[string]string{"type": "unknown type"})
		return
	}
	if len(strings.TrimSpace(body.Title)) < 3 || len(body.Title) > 200 {
		response.ValidationError(w, "Invalid request", map[string]string{"title": "3-200 chars required"})
		return
	}
	if len(strings.TrimSpace(body.Body)) < 10 || len(body.Body) > 5000 {
		response.ValidationError(w, "Invalid request", map[string]string{"body": "10-5000 chars required"})
		return
	}
	var orderID *string
	if body.OrderID != nil && strings.TrimSpace(*body.OrderID) != "" {
		v := strings.TrimSpace(*body.OrderID)
		if _, err := uuid.Parse(v); err != nil {
			response.ValidationError(w, "Invalid order", map[string]string{"orderId": "invalid id"})
			return
		}
		allowed, err := h.store.OwnsOrder(r.Context(), actor.UserID, actor.Role, v)
		if err != nil {
			writeErr(w, h.logger, err)
			return
		}
		if !allowed {
			response.Forbidden(w, "Forbidden")
			return
		}
		orderID = &v
	}
	row, err := h.store.CreateRequest(r.Context(), actor.UserID, orderID, reqType,
		strings.TrimSpace(body.Title), strings.TrimSpace(body.Body))
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	worker.Emit(r.Context(), h.pool, "request.created", "request", itoa64(row.ID), row)
	response.Created(w, row, "Request created")
}

func (h *Handler) feedback(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.actor(r)
	if !ok || actor.Type != "user" {
		response.Unauthorized(w, "Unauthorized")
		return
	}
	var body struct {
		OrderID string `json:"orderId"`
		Quote   string `json:"quote"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if len(strings.TrimSpace(body.Quote)) < 10 {
		response.BadRequest(w, "Feedback too short (min 10)")
		return
	}
	allowed, err := h.store.OwnsOrder(r.Context(), actor.UserID, actor.Role, strings.TrimSpace(body.OrderID))
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	if !allowed {
		response.Forbidden(w, "Forbidden")
		return
	}
	name, business, err := h.store.LeadNameForOrder(r.Context(), strings.TrimSpace(body.OrderID))
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	author := business
	if author == "" {
		author = name
	}
	project, err := h.store.SubmitFeedback(r.Context(), strings.TrimSpace(body.OrderID), strings.TrimSpace(body.Quote), author)
	if err != nil {
		if se, ok := err.(*statusError); ok {
			response.Fail(w, se.code, se.message, "FEEDBACK_FAILED")
			return
		}
		writeErr(w, h.logger, err)
		return
	}
	response.OK(w, project, "Feedback submitted")
}

func (h *Handler) adminRequests(w http.ResponseWriter, r *http.Request) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	requests, err := h.store.ListAllRequestsAdmin(r.Context(), status)
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	response.OK(w, requests, "Requests retrieved")
}

func (h *Handler) decideRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(w, r)
	if !ok {
		return
	}
	var body struct {
		Status           string  `json:"status"`
		AdminNote        *string `json:"adminNote"`
		DriveURL         *string `json:"driveUrl"`
		CalendlyEventURL *string `json:"calendlyEventUrl"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Status != "APPROVED" && body.Status != "REJECTED" {
		response.ValidationError(w, "Invalid status", map[string]string{"status": "must be APPROVED or REJECTED"})
		return
	}
	updated, err := h.store.DecideRequest(r.Context(), id, body.Status, body.AdminNote, body.DriveURL, body.CalendlyEventURL)
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	_, email, _, _ := h.store.RequestAuthor(r.Context(), id)
	if email != "" && h.notifier != nil {
		subject := "Your request was " + strings.ToLower(body.Status)
		if err := h.notifier.SendEmail(r.Context(), email, subject, "<p>"+subject+"</p>"); err != nil {
			h.logger.WarnContext(r.Context(), "request decision email failed", "error", err)
		}
	}
	response.OK(w, updated, "Request "+strings.ToLower(body.Status))
}

// Downloads stream generated PDFs after the ownership check.
func (h *Handler) downloadInvoice(w http.ResponseWriter, r *http.Request) {
	h.serveDoc(w, r, docs.KindInvoice)
}

func (h *Handler) downloadContract(w http.ResponseWriter, r *http.Request) {
	h.serveDoc(w, r, docs.KindContract)
}

func (h *Handler) downloadWelcome(w http.ResponseWriter, r *http.Request) {
	h.serveDoc(w, r, docs.KindWelcome)
}

func (h *Handler) serveDoc(w http.ResponseWriter, r *http.Request, kind docs.Kind) {
	actor, ok := h.actor(r)
	if !ok || actor.Type != "user" {
		response.Unauthorized(w, "Unauthorized")
		return
	}
	orderID := strings.TrimSpace(r.PathValue("id"))
	allowed, err := h.store.OwnsOrder(r.Context(), actor.UserID, actor.Role, orderID)
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	if !allowed {
		response.Forbidden(w, "Forbidden")
		return
	}
	docs.Serve(w, r, h.docs, orderID, kind, h.frontendURL)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func pathInt(w http.ResponseWriter, r *http.Request) (int64, bool) {
	return pathInt64(w, r, "id")
}

func pathInt64(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	raw := strings.TrimSpace(r.PathValue(name))
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(w, "Invalid id")
		return 0, false
	}
	return id, true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		response.BadRequest(w, "Invalid JSON body")
		return false
	}
	return true
}

func writeErr(w http.ResponseWriter, logger *slog.Logger, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		response.NotFound(w, "Resource not found")
		return
	}
	if se, ok := err.(*statusError); ok {
		response.Fail(w, se.code, se.message, "REQUEST_FAILED")
		return
	}
	logger.Error("client store error", "error", err)
	response.Internal(w)
}
