// Package authapi is the platform staff-authentication shell: it owns the
// session directory, token primitives, the /v1/auth routes, and the provider
// registry. Project user tables and login rules live in project packages.
//
// This package must never name a project table. It resolves a session to
// (user_id, tenant_id), then asks the tenant's registered Provider for the
// live profile. That is what makes staff auth repeatable for the next project
// without editing platform code.
package authapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/middleware"
	"github.com/davinakmalyasha/agents-proxy/internal/redisx"
	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
)

// Auth is the platform staff-auth handler. Providers are constructed from the
// project factories registered at init time; tests may add a fixture provider
// with RegisterProvider.
//
// There is deliberately no cached User here. Role and is_active are
// authorization state: a demoted or deactivated owner must lose authority on
// the next request, not after a TTL. The session directory lookup plus one
// project profile read is the price of that guarantee.
type Auth struct {
	// Pool is the tenant/business runtime pool used by project Providers.
	Pool *pgxpool.Pool
	// AuthPool is the dedicated auth_runtime pool used for sessions, MFA,
	// enrollment capabilities, and auth audit writes. It must never be the
	// app_runtime pool in production. Nil falls back to Pool for local tests.
	AuthPool  *pgxpool.Pool
	RDB       *redis.Client
	Providers map[string]Provider

	// Google sign-in (optional; see google.go). Empty client ID =
	// disabled (the /google route answers 503).
	googleClientID  string
	googleClientIDs map[string]string
	googleVerifier  GoogleVerifier

	// LoginRatePerMinute bounds attempts per tenant/email per minute.
	// It is a per-account limit on purpose: the pre-auth IP limiter
	// cannot see the account, and on Vercel every request shares the
	// proxy's socket address unless TRUSTED_PROXY_CIDRS is configured.
	LoginRatePerMinute int
	// LoginLockoutFailures is the number of failed password checks inside
	// LoginLockout that locks the account.
	LoginLockoutFailures int
	// LoginLockout is the sliding failure window and lockout duration.
	LoginLockout time.Duration

	mfaKey          []byte
	requireOwnerMFA bool
}

const (
	defaultLoginRatePerMinute   = 10
	defaultLoginLockoutFailures = 5
	defaultLoginLockout         = 15 * time.Minute
)

// New builds the handler and one provider per registered project. A nil
// Redis client disables the login limiter (tests and local shells); the
// server always passes the real client.
//
// authPool is optional for source compatibility with local/test callers. The
// server must pass its dedicated auth_runtime pool as the third argument.
func New(pool *pgxpool.Pool, rdb *redis.Client, authPool ...*pgxpool.Pool) *Auth {
	var authDB *pgxpool.Pool
	if len(authPool) > 0 {
		authDB = authPool[0]
	}
	return &Auth{
		Pool:                 pool,
		AuthPool:             authDB,
		RDB:                  rdb,
		Providers:            newProviders(pool),
		LoginRatePerMinute:   defaultLoginRatePerMinute,
		LoginLockoutFailures: defaultLoginLockoutFailures,
		LoginLockout:         defaultLoginLockout,
	}
}

// authDB returns the isolated authentication pool. The fallback keeps tests
// and local shells usable; production wiring must provide AuthPool.
func (a *Auth) authDB() *pgxpool.Pool {
	if a != nil && a.AuthPool != nil {
		return a.AuthPool
	}
	if a != nil {
		return a.Pool
	}
	return nil
}

// Routes returns the /v1/auth chi router (mounted under /v1/auth by
// api/router.go).
func (a *Auth) Routes() http.Handler {
	r := chi.NewRouter()
	r.Post("/login", a.login)
	r.Post("/google", a.googleLogin)
	r.Post("/login/mfa", a.loginMFA)
	r.Post("/logout", a.logout)
	r.Get("/me", a.me)
	r.Post("/register", a.register)
	r.Get("/mfa/status", a.mfaStatus)
	r.Post("/mfa/enroll", a.mfaEnroll)
	r.Post("/mfa/verify", a.mfaVerifyEnrollment)
	r.Post("/mfa/recovery-codes", a.mfaRecoveryCodes)
	r.Post("/mfa/disable", a.mfaDisable)
	return r
}

type loginReq struct {
	TenantID string `json:"tenant_id"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (a *Auth) login(w http.ResponseWriter, r *http.Request) {
	var req loginReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.TenantID = strings.ToLower(strings.TrimSpace(req.TenantID))
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if req.TenantID == "" || req.Email == "" || req.Password == "" {
		writeErr(w, http.StatusBadRequest, "tenant_id, email, password required")
		return
	}
	// Grammar and length bounds before any Redis key is built: the
	// subject hash was previously derived from unbounded caller input,
	// which let an attacker mint an unlimited number of limiter keys.
	if !tenantRefRe.MatchString(req.TenantID) {
		writeErr(w, http.StatusBadRequest, "invalid tenant_id")
		return
	}
	if len(req.Email) > 254 {
		writeErr(w, http.StatusBadRequest, "invalid email")
		return
	}
	// bcrypt ignores bytes past 72. Registration rejects that length;
	// login must not silently accept a truncated credential either.
	if len(req.Password) > 72 {
		verifyDummyPassword(req.Password)
		a.recordLoginFailure(r.Context(), loginSubject(req.TenantID, req.Email))
		a.auditLogin(r, req.TenantID, req.Email, "invalid")
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	// Per-account throttle and lockout. The key is a hash of tenant+email,
	// so Redis never holds a raw address. The lockout is evaluated again
	// after the password check: a correct password must still work, or an
	// attacker who knows an email can permanently deny the owner by
	// sending five bad passwords every window.
	subject := loginSubject(req.TenantID, req.Email)
	lockRetry, locked := a.loginLocked(r.Context(), subject)
	lockedFailure := func() bool {
		if !locked {
			return false
		}
		a.auditLogin(r, req.TenantID, req.Email, "locked")
		if lockRetry < 1 {
			lockRetry = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(lockRetry))
		writeErr(w, http.StatusTooManyRequests, "too many login attempts")
		return true
	}
	if retry, limited := a.loginRateLimited(r.Context(), subject); limited {
		a.auditLogin(r, req.TenantID, req.Email, "rate_limited")
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeErr(w, http.StatusTooManyRequests, "too many login attempts")
		return
	}

	p := a.providerFor(req.TenantID)
	if p == nil {
		// Do not reveal whether the tenant exists. Still burn a bcrypt
		// verification and record the failure so timing and lockout are
		// identical to a real account with a wrong password.
		verifyDummyPassword(req.Password)
		a.recordLoginFailure(r.Context(), subject)
		if lockedFailure() {
			return
		}
		a.auditLogin(r, req.TenantID, req.Email, "invalid")
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	creds, err := p.Authenticate(r.Context(), req.TenantID, req.Email)
	if errors.Is(err, ErrInvalidCredentials) {
		verifyDummyPassword(req.Password)
		a.recordLoginFailure(r.Context(), subject)
		if lockedFailure() {
			return
		}
		a.auditLogin(r, req.TenantID, req.Email, "invalid")
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if err != nil {
		slog.Error("login lookup", "tenant", req.TenantID, "err", err)
		writeErr(w, http.StatusInternalServerError, "internal")
		return
	}
	// Always run the bcrypt comparison, even for an inactive account, so a
	// deactivated user is not a timing oracle.
	passwordOK := VerifyPassword(creds.PasswordHash, req.Password)
	if !creds.Active || !passwordOK {
		a.recordLoginFailure(r.Context(), subject)
		if lockedFailure() {
			return
		}
		a.auditLogin(r, req.TenantID, req.Email, "invalid")
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	// Correct credentials clear the failure window before any session
	// write. A later token/DB error is not a password failure.
	a.clearLoginFailures(r.Context(), subject)

	rec, _, err := a.loadMFA(r.Context(), req.TenantID, creds.User.ID)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
		return
	}
	if rec.Enabled {
		challenge, err := a.createMFAChallenge(r.Context(), req.TenantID, creds.User.ID, creds.User.Email)
		if err != nil {
			slog.Error("mfa challenge create", "tenant", req.TenantID, "err", err)
			writeErr(w, http.StatusServiceUnavailable, "MFA challenge unavailable")
			return
		}
		a.auditLogin(r, req.TenantID, req.Email, "mfa_required")
		writeJSON(w, http.StatusOK, map[string]any{
			"mfaRequired": true,
			"mfaToken":    challenge,
			"expires_in":  int(mfaChallengeTTL.Seconds()),
		})
		return
	}
	if a.requireOwnerMFA && creds.User.Role == clientctx.RoleOwner {
		capability, err := a.issueMFAEnrollmentCapability(r.Context(), req.TenantID, creds.User.ID, mfaPurposeEnroll)
		if err != nil {
			slog.Error("mfa enrollment capability create", "tenant", req.TenantID, "err", err)
			writeErr(w, http.StatusServiceUnavailable, "MFA enrollment unavailable")
			return
		}
		a.auditLogin(r, req.TenantID, req.Email, "mfa_enrollment_required")
		// Password verification authorizes bootstrap, but never a full staff
		// session. The opaque capability is short-lived and single-use.
		writeJSON(w, http.StatusOK, map[string]any{
			"mfaEnrollmentRequired": true,
			"enrollmentToken":       capability,
			"expires_in":            int(mfaEnrollmentTTL.Seconds()),
		})
		return
	}
	raw, active, err := a.createStaffSession(r.Context(), req.TenantID, creds.User.ID)
	if err != nil {
		slog.Error("login session insert", "tenant", req.TenantID, "err", err)
		writeErr(w, http.StatusInternalServerError, "internal")
		return
	}
	if !active {
		a.auditLogin(r, req.TenantID, req.Email, "inactive")
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	a.auditLogin(r, req.TenantID, req.Email, "success")

	u := creds.User
	u.TenantID = req.TenantID
	writeJSON(w, http.StatusOK, map[string]any{
		"token": raw,
		"user":  u,
	})
}

// createStaffSession is shared by password login and the MFA second step.
// The definer validates that the tenant is still active.
func (a *Auth) revokeUserSessions(ctx context.Context, tenantID, userID string) error {
	_, err := a.authDB().Exec(ctx,
		`SELECT private.staff_session_revoke_user($1,$2)`, tenantID, userID)
	return err
}

func (a *Auth) createStaffSession(ctx context.Context, tenantID, userID string) (string, bool, error) {
	return a.createStaffSessionWithMethod(ctx, tenantID, userID, "password")
}

// createStaffSessionWithMethod records HOW the session was proven
// (password | mfa | google) so staff_session_recent step-up checks
// can refuse Google-direct sessions (see migration 124). Google
// sessions are fully authenticated — they just are not step-up
// eligible until password/MFA re-proof.
func (a *Auth) createStaffSessionWithMethod(ctx context.Context, tenantID, userID, method string) (string, bool, error) {
	raw, tokenHash, err := GenerateSessionToken()
	if err != nil {
		return "", false, err
	}
	var sessionID *string
	if err := a.authDB().QueryRow(ctx,
		`SELECT private.staff_session_create_m($1, $2::uuid, $3, now() + $4::interval, $5)::text`,
		tenantID, userID, tokenHash, SessionTTL.String(), method,
	).Scan(&sessionID); err != nil {
		return "", false, err
	}
	return raw, sessionID != nil, nil
}

// dummyPasswordHash keeps unknown-tenant and unknown-email login responses
// time-comparable to a real bcrypt verification. Generated once at startup;
// never accepted by any account.
var dummyPasswordHash = func() string {
	h, err := HashPassword("login-timing-equalizer-not-a-password")
	if err != nil {
		return ""
	}
	return h
}()

func verifyDummyPassword(password string) {
	if dummyPasswordHash != "" {
		VerifyPassword(dummyPasswordHash, password)
	}
}

// tenantRefRe mirrors the provisioned tenant grammar (agentconfig.SlugRe).
// Kept local because authapi must not import the records feature (it
// imports authapi), and this is a request-boundary check, not a policy.
var tenantRefRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// loginSubject is the limiter key. Hashing keeps raw emails out of Redis
// (keys can be inspected operationally) while preserving exact scoping.
func loginSubject(tenant, email string) string {
	sum := sha256.Sum256([]byte(tenant + "\x00" + email))
	return hex.EncodeToString(sum[:])
}

// auditLogin appends a durable login outcome. Redis keeps a 15-minute
// failure window; this table answers the after-the-fact question ("who
// guessed passwords against this account last week") that the window
// cannot. It stores the same hashed subject as the limiter, never the
// raw address. Best-effort: an audit outage must not block sign-in.
func (a *Auth) auditLogin(r *http.Request, tenant, email, result string) {
	a.auditAuth(r, tenant, email, "login", result)
}

// auditAuth records password, MFA, recovery, and step-up outcomes on the
// isolated auth pool. event is platform vocabulary; result is bounded by
// migration 109.
func (a *Auth) auditAuth(r *http.Request, tenant, email, event, result string) {
	pool := a.authDB()
	if pool == nil {
		return
	}
	rid, _ := r.Context().Value(middleware.CtxRequestID).(string)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.auth_audit_log
		   (tenant_id, subject_hash, event, result, remote_addr, request_id)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		tenant, loginSubject(tenant, email), event, result,
		requestip.ClientIP(r), rid); err != nil {
		slog.Warn("auth audit insert failed", "tenant", tenant, "event", event, "result", result, "err", err)
	}
}

func (a *Auth) loginPolicy() (rate, failures int, lockout time.Duration) {
	rate, failures, lockout = a.LoginRatePerMinute, a.LoginLockoutFailures, a.LoginLockout
	if rate <= 0 {
		rate = defaultLoginRatePerMinute
	}
	if failures <= 0 {
		failures = defaultLoginLockoutFailures
	}
	if lockout <= 0 {
		lockout = defaultLoginLockout
	}
	return rate, failures, lockout
}

func loginFailureKey(subject string) string { return "auth:login:fail:" + subject }

// loginLocked reports the remaining lockout seconds. Redis errors fail open:
// a cache outage must not lock every staff user out of the product. The
// failure is logged (without email or token) so the outage is visible.
func (a *Auth) loginLocked(ctx context.Context, subject string) (int, bool) {
	if a.RDB == nil {
		return 0, false
	}
	_, maxFailures, lockout := a.loginPolicy()
	key := loginFailureKey(subject)
	n, err := a.RDB.Get(ctx, key).Int()
	if errors.Is(err, redis.Nil) {
		return 0, false
	}
	if err != nil {
		slog.Warn("login lockout check, failing open", "err", err)
		return 0, false
	}
	if n < maxFailures {
		return 0, false
	}
	ttl, err := a.RDB.TTL(ctx, key).Result()
	if err != nil || ttl <= 0 {
		ttl = lockout
	}
	retry := int(ttl.Seconds())
	if retry < 1 {
		retry = 1
	}
	return retry, true
}

// loginRateLimited counts every attempt (success or failure) for one account
// in a fixed one-minute window. The account key is what survives IP rotation
// and NAT sharing, which the pre-auth IP limiter cannot see.
func (a *Auth) loginRateLimited(ctx context.Context, subject string) (int, bool) {
	if a.RDB == nil {
		return 0, false
	}
	rate, _, _ := a.loginPolicy()
	if rate <= 0 {
		return 0, false
	}
	now := time.Now().UTC()
	key := fmt.Sprintf("auth:login:rate:%s:%s", subject, now.Format("200601021504"))
	n, err := redisx.IncrExpireRun(ctx, a.RDB, key, 65*time.Second)
	if err != nil {
		// Redis lost: fall back to a per-process bucket with the same
		// per-account limit. Perfect cross-instance accuracy is not
		// possible here, but unlimited guessing is not acceptable.
		slog.Warn("login rate check, using process-local bucket", "err", err)
		if !middleware.AllowLocal("auth-login", subject, rate) {
			retry := 60 - now.Second()
			if retry < 1 {
				retry = 60
			}
			return retry, true
		}
		return 0, false
	}
	if int(n) > rate {
		retry := 60 - now.Second()
		if retry < 1 {
			retry = 60
		}
		return retry, true
	}
	return 0, false
}

func (a *Auth) recordLoginFailure(ctx context.Context, subject string) {
	if a.RDB == nil {
		return
	}
	_, maxFailures, lockout := a.loginPolicy()
	n, err := redisx.IncrExpireRun(ctx, a.RDB, loginFailureKey(subject), lockout)
	if err != nil {
		slog.Warn("login failure record, failing open", "err", err)
		return
	}
	if int(n) == maxFailures {
		// No email or token in the log: the subject is already hashed.
		slog.Warn("login locked after repeated failures", "failures", n, "lockout", lockout.String())
	}
}

func (a *Auth) clearLoginFailures(ctx context.Context, subject string) {
	if a.RDB == nil {
		return
	}
	if err := a.RDB.Del(ctx, loginFailureKey(subject)).Err(); err != nil {
		slog.Warn("login failure clear", "err", err)
	}
}

func (a *Auth) logout(w http.ResponseWriter, r *http.Request) {
	tok := sessionToken(r)
	if tok != "" {
		// Definer function, not a direct DELETE: the runtime role has no
		// direct DML on public.staff_sessions. Do not claim success if
		// revocation failed: a stolen token would still be valid.
		if _, err := a.authDB().Exec(r.Context(),
			`SELECT private.delete_session($1)`, HashToken(tok)); err != nil {
			slog.Error("logout session delete", "err", err)
			writeErr(w, http.StatusInternalServerError, "internal")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}

// me resolves the session and returns the user.
func (a *Auth) me(w http.ResponseWriter, r *http.Request) {
	tok := sessionToken(r)
	if tok == "" {
		writeErr(w, http.StatusUnauthorized, "missing session token")
		return
	}
	u, err := a.UserByToken(r.Context(), tok)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid or expired session")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

// register creates a staff account. Owner session ONLY — client tokens can
// never mint users (a leaked API token must not become an interactive owner
// login). The first owner is seeded by provisioning, never via an API token.
func (a *Auth) register(w http.ResponseWriter, r *http.Request) {
	sess := sessionToken(r)
	if sess == "" {
		writeErr(w, http.StatusUnauthorized, "owner session required")
		return
	}
	u, err := a.UserByToken(r.Context(), sess)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid or expired session")
		return
	}
	if u.Role != clientctx.RoleOwner {
		writeErr(w, http.StatusForbidden, "owner only")
		return
	}
	recent, err := a.sessionRecent(r.Context(), sess)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "authentication unavailable")
		return
	}
	if !recent {
		a.auditLogin(r, u.TenantID, u.Email, "step_up_required")
		writeErr(w, http.StatusUnauthorized, "recent authentication required")
		return
	}

	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		FullName string `json:"full_name"`
		Phone    string `json:"phone"`
		Role     string `json:"role"` // pegawai (default) | owner
		Code     string `json:"code"` // required when the owner has MFA enabled
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	req.FullName = strings.TrimSpace(req.FullName)
	if !strings.Contains(req.Email, "@") || len(req.Email) > 254 {
		writeErr(w, http.StatusBadRequest, "email invalid")
		return
	}
	if len(req.Password) < 8 {
		writeErr(w, http.StatusBadRequest, "password must be at least 8 characters")
		return
	}
	// bcrypt silently ignores bytes past 72. Reject instead of accepting
	// two different long passwords that unlock the same account.
	if len(req.Password) > 72 {
		writeErr(w, http.StatusBadRequest, "password must be at most 72 bytes")
		return
	}
	newRole := req.Role
	if newRole == "" {
		newRole = clientctx.RoleStaff
	}
	if newRole != clientctx.RoleOwner && newRole != clientctx.RoleStaff {
		writeErr(w, http.StatusBadRequest, "role must be owner or pegawai")
		return
	}
	rec, _, err := a.loadMFA(r.Context(), u.TenantID, u.ID)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
		return
	}
	if rec.Enabled {
		if strings.TrimSpace(req.Code) == "" {
			a.auditLogin(r, u.TenantID, u.Email, "step_up_required")
			writeErr(w, http.StatusUnauthorized, "MFA step-up required")
			return
		}
		ok, err := a.verifyMFACode(r.Context(), u.TenantID, u.ID, req.Code)
		if errors.Is(err, ErrMFATooManyAttempts) {
			writeErr(w, http.StatusTooManyRequests, "too many attempts")
			return
		}
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
			return
		}
		if !ok {
			writeErr(w, http.StatusUnauthorized, "invalid MFA code")
			return
		}
	}
	hash, err := HashPassword(req.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal")
		return
	}

	created, err := a.RegisterUser(r.Context(), u.TenantID, RegisterInput{
		Email:        req.Email,
		PasswordHash: hash,
		Role:         newRole,
		FullName:     req.FullName,
		Phone:        req.Phone,
	})
	switch {
	case errors.Is(err, ErrEmailTaken):
		writeErr(w, http.StatusConflict, "email already registered")
		return
	case errors.Is(err, ErrInvalidRole):
		writeErr(w, http.StatusBadRequest, "role must be owner or pegawai")
		return
	case errors.Is(err, ErrInvalidCredentials):
		writeErr(w, http.StatusUnauthorized, "invalid or expired session")
		return
	case err != nil:
		slog.Error("register insert", "tenant", u.TenantID, "err", err)
		writeErr(w, http.StatusInternalServerError, "internal")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"user": created})
}

func sessionToken(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get("X-Session-Token"))
}

// writeJSON / writeErr use the same wire format as the rest of the API
// ({"error": msg} for errors). Self-contained to avoid an import cycle with
// internal/features/shared/records.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
