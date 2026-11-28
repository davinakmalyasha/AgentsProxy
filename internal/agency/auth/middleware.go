package auth

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/agency/response"
)

// CookieName is the HttpOnly session cookie shared with the Next.js frontend.
const CookieName = "token"

// CookieAuth validates the `token` cookie, enforces the database token version
// (so revoked sessions die instantly), and injects the user actor.
// CookieAuth validates the `token` cookie, enforces the database token version
// (so revoked sessions die instantly), and injects the user actor. When the
// session expires within 7 days the cookie is re-issued, mirroring the
// original sliding-session behavior.
func CookieAuth(secret string, pool *pgxpool.Pool, ttl time.Duration, secure bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cookie, err := r.Cookie(CookieName)
			if err != nil || cookie.Value == "" {
				response.Unauthorized(w, "Unauthorized: No token provided")
				return
			}

			claims, err := ParseJWT(secret, cookie.Value)
			if err != nil {
				clearSessionCookie(w, secure)
				response.Unauthorized(w, "Unauthorized: Invalid token")
				return
			}
			if sessionExpired(claims) {
				clearSessionCookie(w, secure)
				response.Unauthorized(w, "Unauthorized: Session expired, please sign in again")
				return
			}

			var (
				tokenVersion int
				deletedAt    *time.Time
				dbRole       string
			)
			err = pool.QueryRow(r.Context(),
				`SELECT token_version, deleted_at, role FROM users WHERE id = $1`, claims.UserID,
			).Scan(&tokenVersion, &deletedAt, &dbRole)
			if err != nil || deletedAt != nil || tokenVersion != claims.TokenVersion {
				clearSessionCookie(w, secure)
				response.Unauthorized(w, "Unauthorized: Token revoked")
				return
			}

			// Refresh only near the end of the short token, and preserve the
			// original session start. Re-signing with a fresh IssuedAt used to
			// reset the absolute 7-day cap on every request.
			if claims.ExpiresAt != nil && time.Until(claims.ExpiresAt.Time) < ttl/2 {
				startedAt := claims.SessionStart()
				remaining := maxSessionLifetime - time.Since(startedAt)
				if remaining <= 0 {
					clearSessionCookie(w, secure)
					response.Unauthorized(w, "Unauthorized: Session expired, please sign in again")
					return
				}
				cookieTTL := ttl
				if remaining < cookieTTL {
					cookieTTL = remaining
				}
				refreshed, err := SignJWTFrom(secret, ttl, claims.UserID, dbRole, tokenVersion, startedAt)
				if err == nil {
					setSessionCookie(w, refreshed, cookieTTL, secure)
				}
			}

			// Use the live role, not the role frozen in the token, so a
			// demotion/promotion applies immediately.
			actor := Actor{Type: "user", UserID: claims.UserID, Role: dbRole}
			next.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
		})
	}
}

// OptionalCookieAuth resolves a session when one is present, but never
// rejects the request. It exists for public catalog routes whose
// response shape differs for a signed-in editor (draft visibility)
// without turning the route into an authenticated one.
func OptionalCookieAuth(secret string, pool *pgxpool.Pool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cookie, err := r.Cookie(CookieName)
			if err != nil || cookie.Value == "" {
				next.ServeHTTP(w, r)
				return
			}
			claims, err := ParseJWT(secret, cookie.Value)
			if err != nil || sessionExpired(claims) {
				next.ServeHTTP(w, r)
				return
			}
			var (
				tokenVersion int
				deletedAt    *time.Time
				dbRole       string
			)
			if err := pool.QueryRow(r.Context(),
				`SELECT token_version, deleted_at, role FROM users WHERE id = $1`,
				claims.UserID).Scan(&tokenVersion, &deletedAt, &dbRole); err != nil ||
				deletedAt != nil || tokenVersion != claims.TokenVersion {
				next.ServeHTTP(w, r)
				return
			}
			actor := Actor{Type: "user", UserID: claims.UserID, Role: dbRole}
			next.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
		})
	}
}

// maxSessionLifetime is the absolute lifetime of a sliding agency session.
// It is deliberately independent of the JWT TTL.
const maxSessionLifetime = 7 * 24 * time.Hour

func sessionExpired(claims *Claims) bool {
	startedAt := claims.SessionStart()
	return !startedAt.IsZero() && time.Since(startedAt) >= maxSessionLifetime
}

// setSessionCookie writes the session cookie with the same policy the auth
// handler uses (None + Secure when the deployment is HTTPS).
func setSessionCookie(w http.ResponseWriter, token string, ttl time.Duration, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(ttl.Seconds()),
	})
}

// ClearCookie removes the session cookie.
func ClearCookie(w http.ResponseWriter, secure bool) {
	clearSessionCookie(w, secure)
}

func clearSessionCookie(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
}

// SameOrigin rejects a browser mutation whose Origin is neither the API
// host nor the configured frontend. SameSite=Strict does not defend against
// a compromised sibling subdomain; a form POST can still carry the cookie.
// Non-browser clients that send no Origin are left alone.
func SameOrigin(frontendURL string) func(http.Handler) http.Handler {
	frontendHost := ""
	if u, err := url.Parse(strings.TrimSpace(frontendURL)); err == nil {
		frontendHost = strings.ToLower(u.Host)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := strings.TrimSpace(r.Header.Get("Origin"))
			if origin == "" {
				next.ServeHTTP(w, r)
				return
			}
			u, err := url.Parse(origin)
			if err != nil || u.Host == "" {
				response.Forbidden(w, "Forbidden: invalid origin")
				return
			}
			host := strings.ToLower(u.Host)
			if host != strings.ToLower(r.Host) && host != frontendHost {
				response.Forbidden(w, "Forbidden: cross-origin mutation")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RequireRole restricts a route to the given roles.
func RequireRole(roles ...string) func(http.Handler) http.Handler {
	allowed := make(map[string]struct{}, len(roles))
	for _, r := range roles {
		allowed[r] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			actor, ok := ActorFrom(r.Context())
			if !ok || actor.Type != "user" {
				response.Unauthorized(w, "Unauthorized")
				return
			}
			if _, ok := allowed[actor.Role]; !ok {
				response.Forbidden(w, "Forbidden: insufficient role")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// APIKeyAuth validates `Authorization: Bearer <key>`, enforces scopes, and
// injects an agent actor. It also stamps last_used_at.
func APIKeyAuth(pool *pgxpool.Pool, requiredScopes ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			header := r.Header.Get("Authorization")
			if !strings.HasPrefix(header, "Bearer ") {
				response.Unauthorized(w, "Unauthorized: missing bearer key")
				return
			}
			plain, err := NormalizeAPIKey(strings.TrimPrefix(header, "Bearer "))
			if err != nil {
				response.Unauthorized(w, "Unauthorized: invalid api key")
				return
			}

			var (
				id        string
				hash      string
				scopes    []string
				revokedAt *time.Time
			)
			err = pool.QueryRow(r.Context(),
				`SELECT id::text, key_hash, scopes, revoked_at FROM api_keys WHERE key_hash = $1`,
				HashAPIKey(plain),
			).Scan(&id, &hash, &scopes, &revokedAt)
			if err != nil {
				response.Unauthorized(w, "Unauthorized: unknown api key")
				return
			}
			if revokedAt != nil {
				response.Unauthorized(w, "Unauthorized: api key revoked")
				return
			}
			for _, required := range requiredScopes {
				if !HasScope(scopes, required) {
					response.Forbidden(w, "Forbidden: api key missing scope "+required)
					return
				}
			}

			// Best-effort usage stamp; never block the request on it.
			_, _ = pool.Exec(r.Context(), `UPDATE api_keys SET last_used_at = now() WHERE id = $1`, id)

			actor := Actor{Type: "agent", APIKeyID: id, Scopes: scopes}
			next.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
		})
	}
}
