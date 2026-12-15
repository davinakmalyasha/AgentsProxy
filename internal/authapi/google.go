package authapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/api/idtoken"

	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
)

// GoogleClaims is the verified subset of a Google ID token this
// platform consumes. EmailVerified must be true for any login or
// linking decision — an unverified email claim is attacker-controlled.
// IssuedAt/ExpiresAt/JTI/Nonce drive replay hardening: freshness
// window, single-use JTI consumption, and browser-session binding.
type GoogleClaims struct {
	Subject       string
	Email         string
	EmailVerified bool
	IssuedAt      int64
	ExpiresAt     int64
	JTI           string
	Nonce         string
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
	claims := GoogleClaims{Subject: sub, Email: email, EmailVerified: verified}
	if v, ok := payload.Claims["iat"].(float64); ok {
		claims.IssuedAt = int64(v)
	}
	if v, ok := payload.Claims["exp"].(float64); ok {
		claims.ExpiresAt = int64(v)
	}
	claims.JTI, _ = payload.Claims["jti"].(string)
	claims.Nonce, _ = payload.Claims["nonce"].(string)
	return claims, nil
}

// ConfigureGoogle enables POST /v1/auth/google with a default OAuth
// client ID for every tenant. An empty clientID leaves Google login
// disabled (the route answers 503). A nil verifier selects the
// production Google JWKS verifier.
func (a *Auth) ConfigureGoogle(clientID string, v GoogleVerifier) {
	a.googleClientID = strings.TrimSpace(clientID)
	if v == nil {
		v = googleIDTokenVerifier{}
	}
	a.googleVerifier = v
}

// ConfigureGoogleClients additionally binds specific tenants to
// their own OAuth client IDs (audience). A token minted for one
// tenant's client is then invalid for another tenant even when both
// planes share infrastructure. Tenants absent from the map fall back
// to the default client ID from ConfigureGoogle.
func (a *Auth) ConfigureGoogleClients(perTenant map[string]string, def string, v GoogleVerifier) {
	a.googleClientIDs = make(map[string]string, len(perTenant))
	for tenant, id := range perTenant {
		a.googleClientIDs[strings.ToLower(strings.TrimSpace(tenant))] = strings.TrimSpace(id)
	}
	a.ConfigureGoogle(def, v)
}

func (a *Auth) googleClientIDFor(tenantID string) string {
	if id, ok := a.googleClientIDs[tenantID]; ok && id != "" {
		return id
	}
	return a.googleClientID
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
	// Nonce, when present, must equal the token's nonce claim: it
	// binds the credential to the browser session that initiated
	// sign-in (login-CSRF / token-injection defense).
	Nonce string `json:"nonce"`
}

const (
	// googleMaxTokenAge bounds accepted iat age. GIS tokens are
	// minted seconds before use; 5 minutes is generous slack.
	googleMaxTokenAgeSeconds = 300
	googleClockSkewSeconds   = 60
)

// googleLogin is the Google counterpart of password login. The
// credential proof is the verified ID token; everything after it —
// per-account throttling, MFA challenge/enrollment, session
// creation — mirrors login() exactly. Resolution/linking rules live
// in the project's GoogleProvider; there is NO just-in-time account
// creation here or in the interface contract.
func (a *Auth) googleLogin(w http.ResponseWriter, r *http.Request) {
	var req googleLoginReq
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.TenantID = strings.ToLower(strings.TrimSpace(req.TenantID))
	req.IDToken = strings.TrimSpace(req.IDToken)
	req.Nonce = strings.TrimSpace(req.Nonce)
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
	clientID := a.googleClientIDFor(req.TenantID)
	if clientID == "" || a.googleVerifier == nil {
		writeErr(w, http.StatusServiceUnavailable, "google login not configured")
		return
	}

	sharedInvalidSubject := loginSubject(req.TenantID, "\x00google-invalid-token")
	failShared := func() {
		a.recordLoginFailure(r.Context(), sharedInvalidSubject)
		a.auditGoogle(r, req.TenantID, "", "invalid")
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
	}

	// Pre-verification limiters, mirroring password login's
	// limiter-before-provider order: garbage tokens must be refused
	// cheaply (429) instead of forcing a Validate + audit insert
	// per attempt.
	ipSubject := loginSubject(req.TenantID, "\x00ip:"+requestip.ClientIP(r))
	if retry, limited := a.loginRateLimited(r.Context(), ipSubject); limited {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeErr(w, http.StatusTooManyRequests, "too many login attempts")
		return
	}
	if retry, locked := a.loginLocked(r.Context(), sharedInvalidSubject); locked {
		if retry < 1 {
			retry = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeErr(w, http.StatusTooManyRequests, "too many login attempts")
		return
	}

	claims, err := a.googleVerifier.Verify(r.Context(), req.IDToken, clientID)
	if err != nil || claims.Subject == "" || claims.Email == "" || len(claims.Email) > 254 {
		failShared()
		return
	}
	// Replay hardening on the verified claims, before any per-email
	// bucket is touched (a replayed victim token must not lock the
	// victim out): freshness window, single-use JTI, nonce binding.
	now := time.Now().Unix()
	if claims.ExpiresAt > 0 && now >= claims.ExpiresAt {
		failShared()
		return
	}
	if claims.IssuedAt > 0 && (now-claims.IssuedAt > googleMaxTokenAgeSeconds || claims.IssuedAt > now+googleClockSkewSeconds) {
		failShared()
		return
	}
	if claims.JTI != "" && a.RDB == nil {
		// Single-use enforcement needs Redis; without it a replayed
		// token inside its validity window cannot be detected. Fail
		// closed rather than degrade replay protection silently
		// (production always wires Redis; this only bites dev setups
		// that skip it).
		failShared()
		return
	}
	if claims.JTI != "" {
		ttl := time.Duration(claims.ExpiresAt-now) * time.Second
		if ttl <= 0 || ttl > 2*time.Hour {
			ttl = time.Hour
		}
		sum := sha256.Sum256([]byte(claims.JTI))
		key := "auth:google:jti:" + hex.EncodeToString(sum[:])
		set, err := a.RDB.SetNX(r.Context(), key, "1", ttl).Result()
		if err != nil || !set {
			// Redis configured but unreachable: fail closed.
			// Already consumed: replay.
			failShared()
			return
		}
	}
	if req.Nonce != "" {
		if claims.Nonce == "" || subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(req.Nonce)) != 1 {
			failShared()
			return
		}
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
	if a.requireOwnerMFA && u.Role == clientctx.RoleOwner {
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
	raw, active, err := a.createStaffSessionWithMethod(r.Context(), req.TenantID, u.ID, "google")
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
