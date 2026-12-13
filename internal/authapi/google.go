package authapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/api/idtoken"
)

// GoogleClaims is the verified subset of a Google ID token this
// platform consumes. EmailVerified must be true for any login or
// linking decision — an unverified email claim is attacker-controlled.
type GoogleClaims struct {
	Subject       string
	Email         string
	EmailVerified bool
}

// GoogleVerifier validates an ID token against the configured OAuth
// client ID (audience). Injectable so tests never touch the network.
type GoogleVerifier interface {
	Verify(ctx context.Context, idToken, clientID string) (GoogleClaims, error)
}

// googleIDTokenVerifier is the production verifier: Google's own
// idtoken.Validate (signature against Google's JWKS, issuer/audience/
// expiry checks). Token validation errors are deliberately untyped —
// callers map every failure to the same uniform 401.
type googleIDTokenVerifier struct{}

func (googleIDTokenVerifier) Verify(ctx context.Context, idToken, clientID string) (GoogleClaims, error) {
	payload, err := idtoken.Validate(ctx, idToken, clientID)
	if err != nil {
		return GoogleClaims{}, err
	}
	sub, _ := payload.Claims["sub"].(string)
	email, _ := payload.Claims["email"].(string)
	verified, _ := payload.Claims["email_verified"].(bool)
	if sub == "" || email == "" {
		return GoogleClaims{}, fmt.Errorf("google: id token missing sub/email")
	}
	return GoogleClaims{Subject: sub, Email: email, EmailVerified: verified}, nil
}

// ConfigureGoogle enables POST /v1/auth/google. An empty clientID
// leaves Google login disabled (the route answers 503). A nil
// verifier selects the production Google JWKS verifier.
func (a *Auth) ConfigureGoogle(clientID string, v GoogleVerifier) {
	a.googleClientID = strings.TrimSpace(clientID)
	if v == nil {
		v = googleIDTokenVerifier{}
	}
	a.googleVerifier = v
}

// auditGoogle records a Google-login outcome. Event "google" with
// the existing result vocabulary (migration 109) — no new result
// strings, so no vocabulary migration is needed for this feature.
func (a *Auth) auditGoogle(r *http.Request, tenant, email, result string) {
	a.auditAuth(r, tenant, email, "google", result)
}

type googleLoginReq struct {
	TenantID string `json:"tenant_id"`
	IDToken  string `json:"id_token"`
}

// googleLogin is the Google counterpart of password login. The
// credential proof is the verified ID token; everything after it —
// per-account throttling, MFA challenge/enrollment, session
// creation — mirrors login() exactly. Resolution/linking rules live
// in the project's GoogleProvider; there is NO just-in-time account
// creation here or in the interface contract.
func (a *Auth) googleLogin(w http.ResponseWriter, r *http.Request) {
	var req googleLoginReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.TenantID = strings.ToLower(strings.TrimSpace(req.TenantID))
	req.IDToken = strings.TrimSpace(req.IDToken)
	if req.TenantID == "" || req.IDToken == "" {
		writeErr(w, http.StatusBadRequest, "tenant_id and id_token required")
		return
	}
	if !tenantRefRe.MatchString(req.TenantID) {
		writeErr(w, http.StatusBadRequest, "invalid tenant_id")
		return
	}
	if len(req.IDToken) > 8192 {
		writeErr(w, http.StatusBadRequest, "id token invalid")
		return
	}
	if a.googleClientID == "" || a.googleVerifier == nil {
		writeErr(w, http.StatusServiceUnavailable, "google login not configured")
		return
	}

	claims, err := a.googleVerifier.Verify(r.Context(), req.IDToken, a.googleClientID)
	if err != nil || claims.Subject == "" || claims.Email == "" {
		// One shared failure bucket for unverifiable tokens: legit
		// users use their email subject below and are unaffected by
		// an attacker spraying garbage tokens.
		subject := loginSubject(req.TenantID, "\x00google-invalid-token")
		a.recordLoginFailure(r.Context(), subject)
		a.auditGoogle(r, req.TenantID, "", "invalid")
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	email := strings.ToLower(strings.TrimSpace(claims.Email))

	subject := loginSubject(req.TenantID, email)
	lockRetry, locked := a.loginLocked(r.Context(), subject)
	lockedFailure := func() bool {
		if !locked {
			return false
		}
		a.auditGoogle(r, req.TenantID, email, "locked")
		if lockRetry < 1 {
			lockRetry = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(lockRetry))
		writeErr(w, http.StatusTooManyRequests, "too many login attempts")
		return true
	}
	if retry, limited := a.loginRateLimited(r.Context(), subject); limited {
		a.auditGoogle(r, req.TenantID, email, "rate_limited")
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeErr(w, http.StatusTooManyRequests, "too many login attempts")
		return
	}

	fail := func() {
		a.recordLoginFailure(r.Context(), subject)
		if lockedFailure() {
			return
		}
		a.auditGoogle(r, req.TenantID, email, "invalid")
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
	}

	if !claims.EmailVerified {
		fail()
		return
	}
	p := a.providerFor(req.TenantID)
	gp, ok := p.(GoogleProvider)
	if p == nil || !ok {
		// Unknown tenant or a provider without Google support: same
		// uniform failure as a wrong password.
		fail()
		return
	}
	u, err := gp.ResolveGoogleUser(r.Context(), req.TenantID, claims.Subject, email)
	if errors.Is(err, ErrInvalidCredentials) {
		fail()
		return
	}
	if err != nil {
		slog.Error("google login resolve", "tenant", req.TenantID, "err", err)
		writeErr(w, http.StatusInternalServerError, "internal")
		return
	}

	a.clearLoginFailures(r.Context(), subject)

	rec, _, err := a.loadMFA(r.Context(), req.TenantID, u.ID)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
		return
	}
	if rec.Enabled {
		challenge, err := a.createMFAChallenge(r.Context(), req.TenantID, u.ID, u.Email)
		if err != nil {
			slog.Error("mfa challenge create", "tenant", req.TenantID, "err", err)
			writeErr(w, http.StatusServiceUnavailable, "MFA challenge unavailable")
			return
		}
		a.auditGoogle(r, req.TenantID, email, "mfa_required")
		writeJSON(w, http.StatusOK, map[string]any{
			"mfaRequired": true,
			"mfaToken":    challenge,
			"expires_in":  int(mfaChallengeTTL.Seconds()),
		})
		return
	}
	if a.requireOwnerMFA && u.Role == "owner" {
		capability, err := a.issueMFAEnrollmentCapability(r.Context(), req.TenantID, u.ID, mfaPurposeEnroll)
		if err != nil {
			slog.Error("mfa enrollment capability create", "tenant", req.TenantID, "err", err)
			writeErr(w, http.StatusServiceUnavailable, "MFA enrollment unavailable")
			return
		}
		a.auditGoogle(r, req.TenantID, email, "mfa_enrollment_required")
		writeJSON(w, http.StatusOK, map[string]any{
			"mfaEnrollmentRequired": true,
			"enrollmentToken":       capability,
			"expires_in":            int(mfaEnrollmentTTL.Seconds()),
		})
		return
	}
	raw, active, err := a.createStaffSession(r.Context(), req.TenantID, u.ID)
	if err != nil {
		slog.Error("google login session insert", "tenant", req.TenantID, "err", err)
		writeErr(w, http.StatusInternalServerError, "internal")
		return
	}
	if !active {
		a.auditGoogle(r, req.TenantID, email, "inactive")
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	a.auditGoogle(r, req.TenantID, email, "success")

	u.TenantID = req.TenantID
	writeJSON(w, http.StatusOK, map[string]any{
		"token": raw,
		"user":  u,
	})
}
