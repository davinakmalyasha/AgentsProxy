package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
)

// Approval handlers are the human half of the mutating-tool capability.
// The model can create and consume an approval, but only an authenticated
// owner can approve or deny one through this API.
func approvalOwner(r *http.Request, auth *authapi.Auth) (*authapi.User, bool) {
	if auth == nil {
		return nil, false
	}
	tok := strings.TrimSpace(r.Header.Get("X-Session-Token"))
	if tok == "" {
		return nil, false
	}
	u, err := auth.UserByToken(r.Context(), tok)
	if err != nil || u.Role != clientctx.RoleOwner {
		return nil, false
	}
	recent, err := auth.SessionRecent(r.Context(), tok)
	if err != nil || !recent {
		return nil, false
	}
	return u, true
}

func (h *AgentChat) approvalPool() *pgxpool.Pool {
	if h != nil && h.PlatformPool != nil {
		return h.PlatformPool
	}
	if h != nil {
		return h.Pool
	}
	return nil
}

// Approvals lists pending/approved capabilities for the caller's tenant.
func (h *AgentChat) Approvals(w http.ResponseWriter, r *http.Request) {
	u, ok := approvalOwner(r, h.Auth)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "owner session required")
		return
	}
	pool := h.approvalPool()
	if pool == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "approval store unavailable")
		return
	}
	rows, err := pool.Query(r.Context(),
		`SELECT id::text, tool_name, user_id, session_id, args, status, expires_at, created_at
		   FROM private.agent_approval_list($1)`, u.TenantID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	defer rows.Close()
	type item struct {
		ID        string          `json:"id"`
		ToolName  string          `json:"tool_name"`
		UserID    string          `json:"user_id"`
		SessionID string          `json:"session_id"`
		Args      json.RawMessage `json:"args"`
		Status    string          `json:"status"`
		ExpiresAt time.Time       `json:"expires_at"`
		CreatedAt time.Time       `json:"created_at"`
	}
	out := make([]item, 0, 32)
	for rows.Next() {
		var v item
		if err := rows.Scan(&v.ID, &v.ToolName, &v.UserID, &v.SessionID,
			&v.Args, &v.Status, &v.ExpiresAt, &v.CreatedAt); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal")
			return
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": out})
}

// DecideApproval approves or denies one pending capability. Decisions are
// owner-only, tenant-bound, short-lived, and single-use at execution time.
func (h *AgentChat) DecideApproval(w http.ResponseWriter, r *http.Request) {
	u, ok := approvalOwner(r, h.Auth)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "owner session required")
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := uuid.Parse(id); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid approval id")
		return
	}
	var req struct {
		Decision string `json:"decision"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Decision = strings.ToLower(strings.TrimSpace(req.Decision))
	if req.Decision != "approved" && req.Decision != "denied" {
		writeJSONError(w, http.StatusBadRequest, "decision must be approved or denied")
		return
	}
	pool := h.approvalPool()
	if pool == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "approval store unavailable")
		return
	}
	var changed bool
	if err := pool.QueryRow(r.Context(),
		`SELECT private.agent_approval_decide($1::uuid,$2,$3,$4)`,
		id, u.TenantID, u.Email, req.Decision).Scan(&changed); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	if !changed {
		writeJSONError(w, http.StatusNotFound, "approval not found or already decided")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "status": req.Decision})
}
