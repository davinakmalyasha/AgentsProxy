// Package shared holds the small cross-feature helpers every
// D'Blessing feature needs identically: strict JSON decoding,
// recent-auth/MFA step-up for sensitive mutations, staff-session
// gating, and audit-log writes with platform-sourced IP/request-id.
//
// This package registers no feature of its own; genprojects
// blank-imports it like any backend package, harmlessly.
package shared

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/davinakmalyasha/agents-proxy/internal/middleware"
	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
)

// RequireIdentity resolves the request identity exactly like
// records.RequireIdentity, then enforces forced password rotation
// server-side: sessions whose credential was chosen by someone else
// (owner-created accounts, must_change_password=true) may only reach
// the self password patch (PATCH /users/{id}); every other route
// 403s until rotation. Frontend layouts redirect flagged users to
// Ubah Sandi, but the API must not depend on client behavior — a
// temp credential alone grants nothing.
func RequireIdentity(w http.ResponseWriter, r *http.Request) *clientctx.Identity {
	idn := records.RequireIdentity(w, r)
	if idn == nil {
		return nil
	}
	if idn.MustChangePassword && !isSelfPasswordPatch(r, idn) {
		WriteJSONError(w, http.StatusForbidden, "password change required")
		return nil
	}
	return idn
}

// isSelfPasswordPatch admits exactly the caller's own
// PATCH .../users/{own-id} route while forced rotation is pending.
// Matching only on "/users/" would let a flagged owner account patch
// OTHER users (owner tier allows it) before ever rotating its own
// temporary password.
func isSelfPasswordPatch(r *http.Request, idn *clientctx.Identity) bool {
	if r.Method != http.MethodPatch || idn == nil || idn.UserID == "" {
		return false
	}
	path := strings.TrimRight(r.URL.Path, "/")
	const marker = "/users/"
	i := strings.LastIndex(path, marker)
	if i < 0 {
		return false
	}
	id := path[i+len(marker):]
	if id == "" || strings.Contains(id, "/") {
		return false
	}
	return strings.EqualFold(id, idn.UserID)
}

// RequireStaffSession admits a real owner or pegawai SESSION. Client
// tokens and penyewa/public identities are rejected: dblessing
// identity-bearing surfaces never answer to an integration secret.
func RequireStaffSession(w http.ResponseWriter, r *http.Request) *clientctx.Identity {
	idn := RequireIdentity(w, r)
	if idn == nil {
		return nil
	}
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff {
		WriteJSONError(w, http.StatusForbidden, "staff session required")
		return nil
	}
	return idn
}

// RequireStaffOwner admits a real owner SESSION (flag-gated via
// RequireIdentity). Twin of records.RequireStaffOwner for dblessing
// surfaces so forced-rotation applies there too.
func RequireStaffOwner(w http.ResponseWriter, r *http.Request) *clientctx.Identity {
	idn := RequireIdentity(w, r)
	if idn == nil {
		return nil
	}
	if !idn.IsStaffOwner() {
		WriteJSONError(w, http.StatusForbidden, "owner session required")
		return nil
	}
	return idn
}

// RequireStepUp proves recent authentication for a sensitive
// mutation: the session must stem from a password/MFA authentication
// inside the platform recent-auth window, and — when the caller has
// MFA enabled — a fresh MFA/recovery code must verify. Fails closed
// when platform auth is not wired (nil).
func RequireStepUp(auth *authapi.Auth, w http.ResponseWriter, r *http.Request, idn *clientctx.Identity, code string) bool {
	if auth == nil {
		WriteJSONError(w, http.StatusServiceUnavailable, "auth unavailable")
		return false
	}
	if idn == nil || idn.UserID == "" {
		WriteJSONError(w, http.StatusUnauthorized, "identity not resolved")
		return false
	}
	tok := strings.TrimSpace(r.Header.Get("X-Session-Token"))
	recent, err := auth.SessionRecent(r.Context(), tok)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, "internal")
		return false
	}
	if !recent {
		WriteJSONError(w, http.StatusUnauthorized, "recent authentication required")
		return false
	}
	enabled, err := auth.MFAEnabled(r.Context(), idn.TenantID(), idn.UserID)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, "internal")
		return false
	}
	if enabled {
		ok, err := auth.VerifyMFACode(r.Context(), idn.TenantID(), idn.UserID, code)
		if errors.Is(err, authapi.ErrMFATooManyAttempts) {
			WriteJSONError(w, http.StatusTooManyRequests, "too many MFA attempts; try again later")
			return false
		}
		if err != nil {
			WriteJSONError(w, http.StatusInternalServerError, "internal")
			return false
		}
		if !ok {
			auth.RecordStepUpFailure(r, idn.TenantID(), idn.Email)
			WriteJSONError(w, http.StatusUnauthorized, "MFA code invalid or required")
			return false
		}
	}
	return true
}

// DecodeStrict decodes exactly one JSON value, rejecting unknown
// fields so a typo'd field name can never silently no-op behind a
// 200, and rejecting trailing data after the first value.
func DecodeStrict(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		WriteJSONError(w, http.StatusBadRequest, "invalid json")
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		WriteJSONError(w, http.StatusBadRequest, "invalid json")
		return false
	}
	return true
}

// AuditActor is the identity stamped on an audit row. Human paths
// fill it from the request; scheduled/system runs use a synthetic
// actor (Role "system", empty user/request/IP — the schema allows
// empty strings and has no FK on actor_user_id).
type AuditActor struct {
	UserID    string
	Role      string
	RequestID string
	IP        string
}

// WriteAuditActor appends one audit row inside the caller's
// transaction under an explicit actor (the ctx-based core of
// WriteAudit). before/after may be nil (stored as {}). The caller
// must propagate the returned error so a failed audit rolls the
// mutation back (fail-closed forensics).
func WriteAuditActor(ctx context.Context, tx pgx.Tx, tenantID string, actor AuditActor, action, entityType, entityID string, before, after any) error {
	beforeJSON, err := marshalOrEmpty(before)
	if err != nil {
		return err
	}
	afterJSON, err := marshalOrEmpty(after)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO dblessing_audit_log
		  (tenant_id, actor_user_id, actor_role, action, entity_type, entity_id,
		   before_data, after_data, request_id, ip)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8::jsonb, $9, $10)`,
		tenantID, actor.UserID, actor.Role, action, entityType, entityID,
		beforeJSON, afterJSON, actor.RequestID, actor.IP)
	return err
}

// WriteAudit appends one audit row inside the caller's transaction.
// before/after may be nil (stored as {}). IP comes from the platform
// trust-boundary resolver and the request id from middleware
// context — never raw attacker-controlled headers. The caller must
// propagate the returned error so a failed audit rolls the mutation
// back (fail-closed forensics).
func WriteAudit(r *http.Request, tx pgx.Tx, idn *clientctx.Identity, action, entityType, entityID string, before, after any) error {
	rid, _ := r.Context().Value(middleware.CtxRequestID).(string)
	actor := AuditActor{
		UserID:    idn.UserID,
		Role:      idn.Role,
		RequestID: rid,
		IP:        requestip.ClientIP(r),
	}
	return WriteAuditActor(r.Context(), tx, idn.TenantID(), actor, action, entityType, entityID, before, after)
}

func marshalOrEmpty(v any) ([]byte, error) {
	if v == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(v)
}

// ValidImageURL reports whether s is usable as a stored image URL:
// site-relative (single leading slash) or absolute https. Anything
// else (http, protocol-relative, javascript:) is rejected before it
// can reach a public projection or an <img src>. Empty string is
// the caller's "no image" case and returns false here.
func ValidImageURL(s string) bool {
	if strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") {
		return true
	}
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != ""
}
