package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	platformauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/response"
)

var allowedAPIKeyScopes = map[string]bool{
	"agent": true, "agent:read": true, "agent:write": true, "comms:send": true,
}

type apiKeyRow struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Prefix        string     `json:"prefix"`
	Scopes        []string   `json:"scopes"`
	AllowedCIDRs  []string   `json:"allowed_cidrs"`
	CreatedBy     *int64     `json:"created_by"`
	LastUsedAt    *time.Time `json:"last_used_at"`
	LastUsedIP    string     `json:"last_used_ip"`
	ExpiresAt     time.Time  `json:"expires_at"`
	RevokedAt     *time.Time `json:"revoked_at"`
	RevokedReason string     `json:"revoked_reason"`
	RotatedFrom   *string    `json:"rotated_from"`
	CreatedAt     time.Time  `json:"created_at"`
}

func apiKeyActor(r *http.Request) (platformauth.Actor, bool) {
	a, ok := platformauth.ActorFrom(r.Context())
	return a, ok && a.Type == "user" && a.UserID > 0
}

func validAPIKeyCIDRs(raw []string) ([]string, error) {
	if len(raw) > 32 {
		return nil, fmt.Errorf("too many CIDRs (max 32)")
	}
	out := make([]string, 0, len(raw))
	for _, value := range raw {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if strings.Contains(value, "/") {
			p, err := netip.ParsePrefix(value)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q", value)
			}
			if p.Addr().Is4In6() {
				if p.Bits() <= 96 {
					return nil, fmt.Errorf("CIDR %q trusts every IPv4 address", value)
				}
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
			if p.Bits() == 0 {
				return nil, fmt.Errorf("CIDR %q trusts every address", value)
			}
			out = append(out, p.String())
		} else {
			a, err := netip.ParseAddr(value)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q", value)
			}
			out = append(out, a.Unmap().String())
		}
	}
	return out, nil
}

func (h *Handler) listAPIKeys(w http.ResponseWriter, r *http.Request) {
	rows, err := h.pool.Query(r.Context(),
		`SELECT id::text, name, key_prefix, scopes, allowed_cidrs, created_by,
		        last_used_at, last_used_ip, expires_at, revoked_at, revoked_reason,
		        rotated_from::text, created_at
		   FROM api_keys ORDER BY created_at DESC LIMIT 500`)
	if err != nil {
		response.Internal(w)
		return
	}
	defer rows.Close()
	out := make([]apiKeyRow, 0, 32)
	for rows.Next() {
		var v apiKeyRow
		var createdBy pgtype.Int8
		var lastUsed pgtype.Timestamptz
		var revoked pgtype.Timestamptz
		var rotated pgtype.Text
		if err := rows.Scan(&v.ID, &v.Name, &v.Prefix, &v.Scopes, &v.AllowedCIDRs,
			&createdBy, &lastUsed, &v.LastUsedIP, &v.ExpiresAt, &revoked,
			&v.RevokedReason, &rotated, &v.CreatedAt); err != nil {
			response.Internal(w)
			return
		}
		v.CreatedBy = int8Ptr(createdBy)
		v.LastUsedAt = timePtr(lastUsed)
		v.RevokedAt = timePtr(revoked)
		v.RotatedFrom = textPtr(rotated)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		response.Internal(w)
		return
	}
	response.OK(w, out, "API keys retrieved")
}

type createAPIKeyReq struct {
	Name         string   `json:"name"`
	Scopes       []string `json:"scopes"`
	ExpiresDays  int      `json:"expires_days"`
	AllowedCIDRs []string `json:"allowed_cidrs"`
}

func (h *Handler) createAPIKey(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	actor, ok := apiKeyActor(r)
	if !ok {
		response.Unauthorized(w, "Unauthorized")
		return
	}
	var req createAPIKeyReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.BadRequest(w, "Invalid json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 80 {
		response.BadRequest(w, "name must be 1-80 characters")
		return
	}
	if len(req.Scopes) == 0 {
		req.Scopes = []string{"agent"}
	}
	seen := map[string]bool{}
	for _, s := range req.Scopes {
		s = strings.TrimSpace(s)
		if !allowedAPIKeyScopes[s] || seen[s] {
			response.BadRequest(w, "invalid or duplicate scope")
			return
		}
		seen[s] = true
	}
	if req.ExpiresDays == 0 {
		req.ExpiresDays = 90
	}
	if req.ExpiresDays < 1 || req.ExpiresDays > 365 {
		response.BadRequest(w, "expires_days must be 1-365")
		return
	}
	cidrs, err := validAPIKeyCIDRs(req.AllowedCIDRs)
	if err != nil {
		response.BadRequest(w, err.Error())
		return
	}
	key, err := platformauth.GenerateAPIKey()
	if err != nil {
		response.Internal(w)
		return
	}
	var id string
	if err := h.pool.QueryRow(r.Context(),
		`INSERT INTO api_keys (name, key_hash, key_prefix, scopes, created_by,
		                       expires_at, allowed_cidrs)
		 VALUES ($1,$2,$3,$4,$5,now()+($6::text)::interval,$7)
		 RETURNING id::text`,
		req.Name, key.Hash, key.Prefix, req.Scopes, actor.UserID,
		fmt.Sprintf("%d days", req.ExpiresDays), cidrs).Scan(&id); err != nil {
		response.Internal(w)
		return
	}
	_ = h.store.WriteAudit(r.Context(), actor.UserID, "api_key.create", id,
		map[string]any{"name": req.Name, "scopes": req.Scopes, "expires_days": req.ExpiresDays}, clientIP(r))
	response.Created(w, map[string]any{
		"id": id, "name": req.Name, "key": key.Plaintext,
		"prefix": key.Prefix, "scopes": req.Scopes,
		"expires_at": time.Now().Add(time.Duration(req.ExpiresDays) * 24 * time.Hour),
		"warning":    "This key is shown once. Store it now.",
	}, "API key created")
}

func (h *Handler) rotateAPIKey(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	actor, ok := apiKeyActor(r)
	if !ok {
		response.Unauthorized(w, "Unauthorized")
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := uuid.Parse(id); err != nil {
		response.BadRequest(w, "Invalid id")
		return
	}
	key, err := platformauth.GenerateAPIKey()
	if err != nil {
		response.Internal(w)
		return
	}
	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		response.Internal(w)
		return
	}
	defer tx.Rollback(r.Context())
	var name string
	var scopes, cidrs []string
	var days int
	if err := tx.QueryRow(r.Context(),
		`SELECT name, scopes, allowed_cidrs,
		        GREATEST(1, LEAST(365, CEIL(EXTRACT(EPOCH FROM (expires_at-now()))/86400)::int))
		   FROM api_keys WHERE id=$1::uuid AND revoked_at IS NULL AND expires_at > now()
		   FOR UPDATE`, id).
		Scan(&name, &scopes, &cidrs, &days); err != nil {
		if err == pgx.ErrNoRows {
			response.NotFound(w, "API key not found or revoked")
		} else {
			response.Internal(w)
		}
		return
	}
	var newID string
	if err := tx.QueryRow(r.Context(),
		`INSERT INTO api_keys (name, key_hash, key_prefix, scopes, created_by,
		                       expires_at, allowed_cidrs, rotated_from)
		 VALUES ($1,$2,$3,$4,$5,now()+($6::text)::interval,$7,$8::uuid)
		 RETURNING id::text`,
		name, key.Hash, key.Prefix, scopes, actor.UserID,
		fmt.Sprintf("%d days", days), cidrs, id).Scan(&newID); err != nil {
		response.Internal(w)
		return
	}
	if _, err := tx.Exec(r.Context(),
		`UPDATE api_keys SET revoked_at=now(), revoked_reason='rotated' WHERE id=$1::uuid`, id); err != nil {
		response.Internal(w)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		response.Internal(w)
		return
	}
	_ = h.store.WriteAudit(r.Context(), actor.UserID, "api_key.rotate", id,
		map[string]any{"new_id": newID}, clientIP(r))
	response.Created(w, map[string]any{
		"id": newID, "name": name, "key": key.Plaintext,
		"prefix": key.Prefix, "rotated_from": id,
		"warning": "This key is shown once. The previous key is revoked.",
	}, "API key rotated")
}

func (h *Handler) revokeAPIKey(w http.ResponseWriter, r *http.Request) {
	actor, ok := apiKeyActor(r)
	if !ok {
		response.Unauthorized(w, "Unauthorized")
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := uuid.Parse(id); err != nil {
		response.BadRequest(w, "Invalid id")
		return
	}
	tag, err := h.pool.Exec(r.Context(),
		`UPDATE api_keys SET revoked_at=now(), revoked_reason='manual'
		 WHERE id=$1::uuid AND revoked_at IS NULL`, id)
	if err != nil {
		response.Internal(w)
		return
	}
	if tag.RowsAffected() == 0 {
		response.NotFound(w, "API key not found or already revoked")
		return
	}
	_ = h.store.WriteAudit(r.Context(), actor.UserID, "api_key.revoke", id, nil, clientIP(r))
	response.OK(w, map[string]string{"id": id, "status": "revoked"}, "API key revoked")
}
