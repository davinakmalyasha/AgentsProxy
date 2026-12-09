package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/api/idtoken"

	platformauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	ratelimit "github.com/davinakmalyasha/agents-proxy/internal/agency/ratelimit"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/response"
)

// Notifier sends the superadmin OTP email.
type Notifier interface {
	SendEmail(ctx context.Context, to, subject, html string) error
	ResendConfigured() bool
}

// GoogleClaims is the verified identity from a Google ID token.
type GoogleClaims struct {
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
}

// GoogleVerifier validates an ID token against the configured client ID.
// A variable (not a direct call) so tests inject a stub without network.
var GoogleVerifier = func(ctx context.Context, idToken, clientID string) (*GoogleClaims, error) {
	payload, err := idtoken.Validate(ctx, idToken, clientID)
	if err != nil {
		return nil, err
	}
	sub, _ := payload.Claims["sub"].(string)
	email, _ := payload.Claims["email"].(string)
	verified, _ := payload.Claims["email_verified"].(bool)
	name, _ := payload.Claims["name"].(string)
	if sub == "" || email == "" {
		return nil, fmt.Errorf("google: id token missing sub/email")
	}
	return &GoogleClaims{Subject: sub, Email: email, EmailVerified: verified, Name: name}, nil
}

// Handler serves human auth routes.
type Handler struct {
	store          *Store
	pool           *pgxpool.Pool
	logger         *slog.Logger
	jwtSecret      string
	jwtTTL         time.Duration
	secure         bool
	env            string
	googleClientID string
	notifier       Notifier
	signupEnabled  bool
	frontendURL    string
	proxyMode      string
	allowedOrigin  func(string) bool
}

// NewHandler builds an auth handler.
func NewHandler(store *Store, pool *pgxpool.Pool, logger *slog.Logger, jwtSecret string, jwtTTL time.Duration, secure bool, env, googleClientID, frontendURL string, notifier Notifier, signupEnabled bool) *Handler {
	return &Handler{store: store, pool: pool, logger: logger, jwtSecret: jwtSecret, jwtTTL: jwtTTL, secure: secure, env: env, googleClientID: googleClientID, frontendURL: frontendURL, notifier: notifier, signupEnabled: signupEnabled}
}

// WithSameOriginPolicy supplies the trusted-proxy mode and the same
// multi-frontend allowlist used by CORS.
func (h *Handler) WithSameOriginPolicy(proxyMode string, allowed func(string) bool) *Handler {
	h.proxyMode = proxyMode
	h.allowedOrigin = allowed
	return h
}

// RegisterRoutes mounts auth chi routes (mounted under /api/v1/auth).
func (h *Handler) RegisterRoutes(r chi.Router, loginLimiter *ratelimit.RateLimiter) {
	cookieGuard := platformauth.CookieAuth(h.jwtSecret, h.pool, h.jwtTTL, h.secure)
	sameOrigin := platformauth.SameOriginWith(h.frontendURL, h.proxyMode, h.allowedOrigin)
	r.Get("/config", h.config)
	// Login/register set cookies and must not be triggerable from a
	// same-site attacker form. Non-browser clients send no Origin.
	r.With(loginLimiter.Limit, sameOrigin).Post("/login", h.login)
	r.With(loginLimiter.Limit, sameOrigin).Post("/login/verify", h.loginVerify)
	r.With(loginLimiter.Limit, sameOrigin).Post("/google", h.google)
	r.With(loginLimiter.Limit, sameOrigin).Post("/register", h.register)
	r.With(loginLimiter.Limit, sameOrigin).Post("/register/verify", h.registerVerify)
	r.With(loginLimiter.Limit, sameOrigin).Post("/register/resend", h.registerResend)
	r.With(loginLimiter.Limit, sameOrigin).Post("/password/forgot", h.passwordForgot)
	r.With(loginLimiter.Limit, sameOrigin).Post("/password/reset", h.passwordReset)
	r.With(cookieGuard, sameOrigin).Post("/logout", h.logout)
	r.With(cookieGuard).Get("/me", h.me)
	r.With(cookieGuard, sameOrigin).Post("/change-password", h.changePassword)
}

// config is the public auth capabilities probe used by the login UI.
func (h *Handler) config(w http.ResponseWriter, r *http.Request) {
	response.OK(w, map[string]any{
		"googleEnabled":        h.googleClientID != "",
		"signupEnabled":        h.signupAvailable(),
		"passwordResetEnabled": h.passwordResetAvailable(),
	}, "Auth config retrieved")
}

// passwordResetAvailable mirrors signupAvailable: resets can only be
// delivered when the mail provider is configured (dev logs the token
// path otherwise). The UI hides the flow when false.
func (h *Handler) passwordResetAvailable() bool {
	if !strings.EqualFold(h.env, "development") {
		return h.notifier != nil && h.notifier.ResendConfigured()
	}
	return true
}

// signupAvailable reports whether self-service registration can actually
// deliver its verification email. Development stays usable without Resend
// (the code is logged); production fails closed.
func (h *Handler) signupAvailable() bool {
	if !h.signupEnabled {
		return false
	}
	if !strings.EqualFold(h.env, "development") {
		return h.notifier != nil && h.notifier.ResendConfigured()
	}
	return true
}

// deliverCode sends a verification code, or logs it in development when no
// email provider is configured. Production never silently succeeds.
func (h *Handler) deliverCode(ctx context.Context, to, subject, code, purpose string) error {
	html := "<p>Your DFD verification code is:</p><h1>" + code + "</h1><p>It expires in 10 minutes. If you didn't request this, ignore this email.</p>"
	if h.notifier == nil || !h.notifier.ResendConfigured() {
		// Never print a live OTP outside development: staging logs are
		// shipped to the same drain as production, and a verification
		// code is a login credential.
		if !strings.EqualFold(h.env, "development") {
			return errors.New("email provider not configured")
		}
		if h.logger != nil {
			h.logger.InfoContext(ctx, "dev verification code", "purpose", purpose, "code", code)
		}
		return nil
	}
	return h.notifier.SendEmail(ctx, to, subject, html)
}

func (h *Handler) register(w http.ResponseWriter, r *http.Request) {
	if !h.signupAvailable() {
		response.Fail(w, http.StatusServiceUnavailable, "Self-service signup is not available yet", "SIGNUP_DISABLED")
		return
	}
	var body struct {
		Name     string `json:"name"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	email := NormalizeEmail(body.Email)
	if len(name) < 2 {
		response.ValidationError(w, "Invalid signup", map[string]string{"name": "min 2 chars"})
		return
	}
	if !strings.Contains(email, "@") || len(email) < 5 {
		response.ValidationError(w, "Invalid signup", map[string]string{"email": "invalid email"})
		return
	}
	if !ValidPassword(body.Password) {
		response.ValidationError(w, "Invalid signup", map[string]string{
			"password": "min 8 chars with letters and numbers",
		})
		return
	}
	username, err := h.freeUsername(r.Context(), name, email)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "signup username failed", "error", err)
		response.Internal(w)
		return
	}
	passwordHash, err := platformauth.HashPassword(body.Password)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "signup hash failed", "error", err)
		response.Internal(w)
		return
	}
	code, err := generateOTPCode()
	if err != nil {
		h.logger.ErrorContext(r.Context(), "signup code failed", "error", err)
		response.Internal(w)
		return
	}
	secret, err := generateOpaqueToken()
	if err != nil {
		h.logger.ErrorContext(r.Context(), "signup secret failed", "error", err)
		response.Internal(w)
		return
	}
	signupID, err := h.store.CreateSignup(r.Context(), username, email, passwordHash,
		HashOTPCode(code), HashSignupSecret(secret), OTPTTL)
	if err != nil {
		switch {
		case errors.Is(err, errEmailTaken):
			response.Fail(w, http.StatusConflict, "Email already registered — sign in instead", "EMAIL_TAKEN")
		case errors.Is(err, errSignupPending):
			response.Fail(w, http.StatusConflict,
				"A signup is already pending for this email — use the code already sent or wait for it to expire",
				"SIGNUP_PENDING")
		default:
			h.logger.ErrorContext(r.Context(), "signup store failed", "error", err)
			response.Internal(w)
		}
		return
	}
	if err := h.deliverCode(r.Context(), email, "Your DFD verification code", code, "signup"); err != nil {
		if delErr := h.store.DeleteSignup(r.Context(), signupID); delErr != nil {
			h.logger.ErrorContext(r.Context(), "signup cleanup failed", "error", delErr)
		}
		h.logger.ErrorContext(r.Context(), "signup email failed", "error", err)
		response.Fail(w, http.StatusBadGateway, "Could not send the verification email — try Google sign-in", "SIGNUP_EMAIL_FAILED")
		return
	}
	response.Created(w, map[string]any{
		"signupId":     signupID,
		"signupSecret": secret,
		"email":        maskEmail(email),
		"otpRequired":  true,
	}, "Verification code sent")
}

func (h *Handler) registerVerify(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SignupID     int64  `json:"signupId"`
		SignupSecret string `json:"signupSecret"`
		Code         string `json:"code"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	code := strings.TrimSpace(body.Code)
	if body.SignupID == 0 || strings.TrimSpace(body.SignupSecret) == "" || code == "" {
		response.BadRequest(w, "signupId, signupSecret and code are required")
		return
	}
	user, version, ok, locked, err := h.store.VerifySignup(r.Context(), body.SignupID, body.SignupSecret, code)
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			response.Unauthorized(w, "Invalid or expired code")
		case errors.Is(err, errEmailTaken):
			response.Fail(w, http.StatusConflict, "Email already registered — sign in instead", "EMAIL_TAKEN")
		default:
			h.logger.ErrorContext(r.Context(), "signup verify failed", "error", err)
			response.Internal(w)
		}
		return
	}
	if locked {
		response.Fail(w, http.StatusTooManyRequests, "Too many attempts, request a new code", "SIGNUP_LOCKED")
		return
	}
	if !ok {
		response.Unauthorized(w, "Invalid or expired code")
		return
	}
	token, err := platformauth.SignJWT(h.jwtSecret, h.jwtTTL, user.ID, user.Role, version)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "signup sign failed", "error", err)
		response.Internal(w)
		return
	}
	h.setCookie(w, token)
	response.Created(w, map[string]any{"user": user}, "Account created")
}

func (h *Handler) registerResend(w http.ResponseWriter, r *http.Request) {
	if !h.signupAvailable() {
		response.Fail(w, http.StatusServiceUnavailable, "Self-service signup is not available yet", "SIGNUP_DISABLED")
		return
	}
	var body struct {
		SignupID     int64  `json:"signupId"`
		SignupSecret string `json:"signupSecret"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.SignupID == 0 || strings.TrimSpace(body.SignupSecret) == "" {
		response.BadRequest(w, "signupId and signupSecret are required")
		return
	}
	code, err := generateOTPCode()
	if err != nil {
		h.logger.ErrorContext(r.Context(), "signup resend code failed", "error", err)
		response.Internal(w)
		return
	}
	email, err := h.store.ResendSignup(r.Context(), body.SignupID, body.SignupSecret, HashOTPCode(code), OTPTTL)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			response.NotFound(w, "Signup not found or already completed")
			return
		}
		h.logger.ErrorContext(r.Context(), "signup resend failed", "error", err)
		response.Internal(w)
		return
	}
	if err := h.deliverCode(r.Context(), email, "Your DFD verification code", code, "signup-resend"); err != nil {
		h.logger.ErrorContext(r.Context(), "signup resend email failed", "error", err)
		response.Fail(w, http.StatusBadGateway, "Could not send the verification email — try Google sign-in", "SIGNUP_EMAIL_FAILED")
		return
	}
	response.OK(w, map[string]any{"email": maskEmail(email), "otpRequired": true}, "Verification code sent")
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Identity string `json:"identity"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	identity := strings.TrimSpace(body.Identity)
	if identity == "" {
		identity = strings.TrimSpace(body.Email)
	}
	if identity == "" || body.Password == "" || len(identity) > 254 || len(body.Password) > 72 {
		// Same generic message as a real failure — no enumeration.
		response.Unauthorized(w, "Invalid credentials")
		return
	}
	user, hash, version, deletedAt, err := h.store.FindForLoginIdentity(r.Context(), identity)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		h.logger.ErrorContext(r.Context(), "login lookup failed", "error", err)
		response.Internal(w)
		return
	}
	active := err == nil && deletedAt == nil
	// Always run the bcrypt comparison, including for inactive or
	// Google-only accounts, so lockout/timing behavior stays uniform.
	passwordOK := SecureCompare(body.Password, hash)
	if !active || !passwordOK || !user.PasswordLoginEnabled {
		response.Unauthorized(w, "Invalid credentials")
		return
	}
	if user.Role == "SUPERADMIN" {
		h.startOTP(w, r, user)
		return
	}
	token, err := platformauth.SignJWT(h.jwtSecret, h.jwtTTL, user.ID, user.Role, version)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "login sign failed", "error", err)
		response.Internal(w)
		return
	}
	h.setCookie(w, token)
	response.OK(w, map[string]any{"user": user}, "Login successful")
}

// startOTP issues the second-step email code for superadmins.
func (h *Handler) startOTP(w http.ResponseWriter, r *http.Request, user User) {
	if strings.EqualFold(h.env, "production") && (h.notifier == nil || !h.notifier.ResendConfigured()) {
		// Fail closed in production: password alone must never suffice.
		if h.logger != nil {
			h.logger.WarnContext(r.Context(), "otp email unavailable", "user", user.ID)
		}
		response.Fail(w, http.StatusServiceUnavailable, "Email verification unavailable, try again later", "OTP_UNAVAILABLE")
		return
	}
	code, err := generateOTPCode()
	if err != nil {
		h.logger.ErrorContext(r.Context(), "otp generate failed", "error", err)
		response.Internal(w)
		return
	}
	challenge, err := generateOpaqueToken()
	if err != nil {
		h.logger.ErrorContext(r.Context(), "otp challenge failed", "error", err)
		response.Internal(w)
		return
	}
	if err := h.store.CreateLoginOTP(r.Context(), user.ID, HashOTPCode(code),
		HashSignupSecret(challenge), OTPTTL); err != nil {
		h.logger.ErrorContext(r.Context(), "otp store failed", "error", err)
		response.Internal(w)
		return
	}
	if err := h.deliverCode(r.Context(), user.Email, "Your DFD sign-in code", code, "login-otp"); err != nil {
		h.logger.ErrorContext(r.Context(), "otp send failed", "error", err)
		response.Fail(w, http.StatusBadGateway, "Could not send verification email", "OTP_SEND_FAILED")
		return
	}
	// The browser must echo the opaque challenge; never accept a raw userId
	// here. A sequential user ID let anyone burn a victim's OTP attempts.
	response.OK(w, map[string]any{
		"otpRequired": true,
		"otpToken":    challenge,
		"email":       maskEmail(user.Email),
	}, "Verification code sent")
}

func (h *Handler) loginVerify(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OTPToken string `json:"otpToken"`
		Code     string `json:"code"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	code := strings.TrimSpace(body.Code)
	if strings.TrimSpace(body.OTPToken) == "" || code == "" {
		response.BadRequest(w, "otpToken and code are required")
		return
	}
	userID, ok, locked, err := h.store.VerifyLoginOTPByChallenge(r.Context(),
		HashSignupSecret(strings.TrimSpace(body.OTPToken)), code)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			response.Unauthorized(w, "Invalid or expired code")
			return
		}
		h.logger.ErrorContext(r.Context(), "otp verify failed", "error", err)
		response.Internal(w)
		return
	}
	if locked {
		response.Fail(w, http.StatusTooManyRequests, "Too many attempts, request a new code", "OTP_LOCKED")
		return
	}
	if !ok {
		response.Unauthorized(w, "Invalid or expired code")
		return
	}
	user, err := h.store.GetProfile(r.Context(), userID)
	if err != nil {
		h.clearCookie(w)
		response.Unauthorized(w, "Not authenticated")
		return
	}
	if user.Role != "SUPERADMIN" {
		response.Unauthorized(w, "Invalid or expired code")
		return
	}
	version, err := h.store.TokenVersion(r.Context(), user.ID)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "otp version failed", "error", err)
		response.Internal(w)
		return
	}
	token, err := platformauth.SignJWT(h.jwtSecret, h.jwtTTL, user.ID, user.Role, version)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "otp sign failed", "error", err)
		response.Internal(w)
		return
	}
	h.setCookie(w, token)
	response.OK(w, map[string]any{"user": user}, "Login successful")
}

// google implements "Continue with Google": verified ID token in, session
// cookie out. Unknown verified emails JIT-provision CLIENT accounts
// ("Get started"); existing accounts link by verified email. Roles never
// come from Google.
//
// Staff rows (SUPERADMIN, EDITOR) may also sign in with Google, but only
// when the verified Google email already belongs to that staff row: the
// subject is linked, then the same second step as password login applies
// (email OTP for SUPERADMIN, direct session for EDITOR). Google never
// creates a staff row and never widens what the account can do.
func (h *Handler) google(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDToken string `json:"idToken"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.IDToken) == "" {
		response.BadRequest(w, "idToken is required")
		return
	}
	if h.googleClientID == "" {
		response.Fail(w, http.StatusServiceUnavailable, "Google login is not configured", "GOOGLE_DISABLED")
		return
	}
	claims, err := GoogleVerifier(r.Context(), strings.TrimSpace(body.IDToken), h.googleClientID)
	if err != nil {
		response.Unauthorized(w, "Invalid Google credential")
		return
	}
	if !claims.EmailVerified {
		response.Fail(w, http.StatusBadRequest, "Google email is not verified", "GOOGLE_UNVERIFIED")
		return
	}
	user, version, err := h.store.FindByGoogleSub(r.Context(), claims.Subject)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		h.logger.ErrorContext(r.Context(), "google lookup failed", "error", err)
		response.Internal(w)
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		// No linked subject yet. A verified Google email that already
		// belongs to a staff row links the subject to that row — no new
		// account is created, so the signup gate does not apply. This is
		// how an existing admin enables Google sign-in for themselves.
		if staff, sver, serr := h.store.FindByEmail(r.Context(), claims.Email); serr == nil {
			if staff.Role != "CLIENT" {
				if lerr := h.store.LinkGoogleSub(r.Context(), staff.ID, claims.Subject); lerr != nil {
					h.logger.ErrorContext(r.Context(), "google staff link failed", "error", lerr)
					response.Internal(w)
					return
				}
				user, version = staff, sver
				h.staffGoogle(w, r, user)
				return
			}
		} else if !errors.Is(serr, pgx.ErrNoRows) {
			h.logger.ErrorContext(r.Context(), "google email lookup failed", "error", serr)
			response.Internal(w)
			return
		}
		// The password door honours SIGNUP_ENABLED; the Google door used
		// to JIT-provision regardless, which made self-registration
		// possible while operators believed it was off.
		if !h.signupAvailable() {
			response.Fail(w, http.StatusForbidden,
				"Self-service signup is disabled", "SIGNUP_DISABLED")
			return
		}
		user, version, err = h.linkOrProvision(r.Context(), claims)
		if err != nil {
			if errors.Is(err, errGoogleStaff) {
				// Race with a concurrently created staff row: resolve it
				// down the staff path instead of failing with a stale
				// "use password" message.
				if staff, _, serr := h.store.FindByEmail(r.Context(), claims.Email); serr == nil && staff.Role != "CLIENT" {
					if lerr := h.store.LinkGoogleSub(r.Context(), staff.ID, claims.Subject); lerr == nil {
						h.staffGoogle(w, r, staff)
						return
					}
				}
				response.Forbidden(w, "Staff Google sign-in failed, try again")
				return
			}
			h.logger.ErrorContext(r.Context(), "google provision failed", "error", err)
			response.Internal(w)
			return
		}
	}
	// A linked staff row signs in through the same staff path as a fresh
	// link (this also covers rows linked by an older build).
	if user.Role != "CLIENT" {
		h.staffGoogle(w, r, user)
		return
	}
	token, err := platformauth.SignJWT(h.jwtSecret, h.jwtTTL, user.ID, user.Role, version)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "google sign failed", "error", err)
		response.Internal(w)
		return
	}
	h.setCookie(w, token)
	response.OK(w, map[string]any{"user": user}, "Login successful")
}

// staffGoogle completes a Google sign-in for a staff row: SUPERADMIN gets
// the same email-OTP second step as password login, EDITOR gets a session
// directly, mirroring the password flow per role. The version is read
// fresh so a revocation between link and sign-in still fails closed.
func (h *Handler) staffGoogle(w http.ResponseWriter, r *http.Request, user User) {
	if user.Role == "SUPERADMIN" {
		h.startOTP(w, r, user)
		return
	}
	version, err := h.store.TokenVersion(r.Context(), user.ID)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "google staff version failed", "error", err)
		response.Internal(w)
		return
	}
	token, err := platformauth.SignJWT(h.jwtSecret, h.jwtTTL, user.ID, user.Role, version)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "google staff sign failed", "error", err)
		response.Internal(w)
		return
	}
	h.setCookie(w, token)
	response.OK(w, map[string]any{"user": user}, "Login successful")
}

// linkOrProvision binds a verified Google identity: existing email links,
// unknown email provisions a CLIENT.
func (h *Handler) linkOrProvision(ctx context.Context, claims *GoogleClaims) (User, int, error) {
	if existing, version, err := h.store.FindByEmail(ctx, claims.Email); err == nil {
		// Never let Google attach to a staff credential: that would bypass
		// the superadmin password + email-code requirement.
		if existing.Role != "CLIENT" {
			return User{}, 0, errGoogleStaff
		}
		if err := h.store.LinkGoogleSub(ctx, existing.ID, claims.Subject); err != nil {
			return User{}, 0, err
		}
		return existing, version, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return User{}, 0, err
	}
	username, err := h.freeUsername(ctx, claims.Name, claims.Email)
	if err != nil {
		return User{}, 0, err
	}
	return h.store.CreateClientUser(ctx, username, claims.Email, claims.Subject)
}

// freeUsername derives a unique username from a display name or email.
func (h *Handler) freeUsername(ctx context.Context, name, email string) (string, error) {
	base := strings.ToLower(strings.TrimSpace(name))
	base = strings.Map(func(c rune) rune {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_', c == '-':
			return c
		case c == ' ' || c == '.' || c == '@':
			return '_'
		default:
			return -1
		}
	}, base)
	if base == "" {
		base = strings.ToLower(strings.TrimSpace(email))
		if at := strings.Index(base, "@"); at > 0 {
			base = base[:at]
		}
	}
	if base == "" {
		base = "client"
	}
	if len(base) > 30 {
		base = strings.TrimRight(base[:30], "_-")
	}
	candidate := base
	// Bounded: sequential probing could spin unbounded queries against
	// a pathological username space. After 50 suffixes, fall back to a
	// random suffix (same cap pattern as VerifySignup).
	for i := 2; i <= 50; i++ {
		taken, err := h.store.UsernameTaken(ctx, candidate)
		if err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
		candidate = fmt.Sprintf("%s%d", base, i)
	}
	suffix, err := generateOpaqueToken()
	if err != nil {
		return "", err
	}
	return base + "-" + suffix[:8], nil
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	if actor, ok := platformauth.ActorFrom(r.Context()); ok && actor.Type == "user" {
		if err := h.store.BumpTokenVersion(r.Context(), actor.UserID); err != nil {
			h.logger.ErrorContext(r.Context(), "logout token bump failed", "error", err)
			response.Internal(w)
			return
		}
	}
	h.clearCookie(w)
	response.OK(w, nil, "Logged out and tokens invalidated")
}

func (h *Handler) me(w http.ResponseWriter, r *http.Request) {
	actor, ok := platformauth.ActorFrom(r.Context())
	if !ok || actor.Type != "user" {
		response.Unauthorized(w, "Not authenticated")
		return
	}
	user, err := h.store.GetProfile(r.Context(), actor.UserID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			h.clearCookie(w)
			response.Unauthorized(w, "Not authenticated")
			return
		}
		h.logger.ErrorContext(r.Context(), "me failed", "error", err)
		response.Internal(w)
		return
	}
	response.OK(w, map[string]any{"user": user}, "User profile retrieved")
}

// passwordForgot emails a single-use reset link when the account exists
// and can actually use it. The response is identical either way (no
// account enumeration): unknown emails, Google-only accounts, and
// mail outages all answer the same neutral message.
func (h *Handler) passwordForgot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	email := NormalizeEmail(body.Email)
	neutral := func() {
		response.OK(w, nil, "If an account exists for that email, a reset link is on its way")
	}
	if !strings.Contains(email, "@") || len(email) < 5 {
		neutral()
		return
	}
	if h.notifier == nil || !h.notifier.ResendConfigured() {
		if !strings.EqualFold(h.env, "development") {
			// Fail closed: nothing was sent, so say nothing that
			// implies it was.
			response.Fail(w, http.StatusServiceUnavailable, "Email delivery is not configured", "EMAIL_NOT_CONFIGURED")
			return
		}
	}
	token, err := generateOpaqueToken()
	if err != nil {
		h.logger.ErrorContext(r.Context(), "reset token failed", "error", err)
		neutral()
		return
	}
	created, err := h.store.CreatePasswordReset(r.Context(), email, HashResetToken(token), PasswordResetTTL)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "password reset store failed", "error", err)
		neutral()
		return
	}
	if !created {
		neutral()
		return
	}
	link := strings.TrimSuffix(h.frontendURL, "/") + "/client/reset-password?token=" + token
	html := "<p>We received a request to reset your DFD password.</p>" +
		"<p><a href=\"" + link + "\">Reset your password</a></p>" +
		"<p>This link expires in 30 minutes and works once. If you didn't request it, ignore this email — your password is unchanged.</p>"
	if err := h.notifier.SendEmail(r.Context(), email, "Reset your DFD password", html); err != nil {
		h.logger.ErrorContext(r.Context(), "password reset email failed", "error", err)
	}
	neutral()
}

// passwordReset consumes a reset token and sets the new password. Every
// existing session dies (token_version bump in the store).
func (h *Handler) passwordReset(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token       string `json:"token"`
		NewPassword string `json:"newPassword"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	token := strings.TrimSpace(body.Token)
	if token == "" || !ValidPassword(body.NewPassword) {
		response.ValidationError(w, "Invalid password reset", map[string]string{
			"newPassword": "New password must be at least 8 characters with letters and numbers",
		})
		return
	}
	hash, err := platformauth.HashPassword(body.NewPassword)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "reset hash failed", "error", err)
		response.Internal(w)
		return
	}
	_, ok, err := h.store.ResetPasswordByToken(r.Context(), HashResetToken(token), hash)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "password reset failed", "error", err)
		response.Internal(w)
		return
	}
	if !ok {
		response.Fail(w, http.StatusBadRequest, "This reset link is invalid or has expired", "RESET_TOKEN_INVALID")
		return
	}
	response.OK(w, nil, "Password updated — sign in with your new password")
}

func (h *Handler) changePassword(w http.ResponseWriter, r *http.Request) {
	actor, ok := platformauth.ActorFrom(r.Context())
	if !ok || actor.Type != "user" {
		response.Unauthorized(w, "Not authenticated")
		return
	}
	var body struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.CurrentPassword == "" || !ValidPassword(body.NewPassword) {
		response.ValidationError(w, "Invalid password change", map[string]string{
			"newPassword": "New password must be at least 8 characters with letters and numbers",
		})
		return
	}
	hash, err := platformauth.HashPassword(body.NewPassword)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "hash failed", "error", err)
		response.Internal(w)
		return
	}
	version, err := h.store.ChangePassword(r.Context(), actor.UserID, body.CurrentPassword, hash)
	if err != nil {
		if errors.Is(err, errWrongPassword) {
			response.Unauthorized(w, "Current password is incorrect")
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			h.clearCookie(w)
			response.Unauthorized(w, "Not authenticated")
			return
		}
		h.logger.ErrorContext(r.Context(), "change password failed", "error", err)
		response.Internal(w)
		return
	}
	// Re-issue this session; every other session is now dead (tokenVersion++).
	profile, err := h.store.GetProfile(r.Context(), actor.UserID)
	if err != nil {
		h.clearCookie(w)
		response.Unauthorized(w, "Not authenticated")
		return
	}
	token, err := platformauth.SignJWT(h.jwtSecret, h.jwtTTL, profile.ID, profile.Role, version)
	if err != nil {
		response.Internal(w)
		return
	}
	h.setCookie(w, token)
	response.OK(w, nil, "Password changed")
}

// generateOTPCode returns a zero-padded 6-digit code from crypto/rand.
func generateOTPCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// generateOpaqueToken returns 32 random bytes as hex. It is used for the
// signup capability and the post-password OTP challenge; only its SHA-256
// hash is persisted.
func generateOpaqueToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// maskEmail hides most of the local part (otp step response only).
func maskEmail(email string) string {
	at := strings.Index(email, "@")
	if at <= 1 {
		return "***"
	}
	local := email[:at]
	if len(local) > 2 {
		local = local[:2] + "***"
	} else {
		local = local[:1] + "***"
	}
	return local + email[at:]
}

func (h *Handler) setCookie(w http.ResponseWriter, token string) {
	// The Vercel frontend proxies /api/v1 on its own origin (rewrites), so
	// the session is first-party and Strict is safe (and CSRF-resistant).
	http.SetCookie(w, &http.Cookie{
		Name:     platformauth.CookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   h.secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(h.jwtTTL.Seconds()),
	})
}

func (h *Handler) clearCookie(w http.ResponseWriter) {
	platformauth.ClearCookie(w, h.secure)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		response.BadRequest(w, "Invalid JSON body")
		return false
	}
	return true
}
