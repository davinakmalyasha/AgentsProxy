package auth

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/agency/response"
	"github.com/davinakmalyasha/agents-proxy/internal/middleware"
	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
)

// CookieName is the HttpOnly session cookie shared with the Next.js frontend.
const CookieName = "token"

// CookieAuth validates the `token` cookie, enforces the database token version
// (so revoked sessions die instantly), and injects the user actor.
// CookieAuth validates the `token` cookie, enforces the database token version
// (so revoked sessions die instantly), and injects the user actor. When the
// session expires within 90 days the cookie is re-issued, mirroring the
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
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				// Transient DB failure is NOT a revocation: 503 without
				// clearing the cookie (a pool blip must not log out
				// every user). Mirrors the login handler's shape.
				slog.ErrorContext(r.Context(), "session lookup failed (transient)", "error", err)
				response.Fail(w, http.StatusServiceUnavailable, "Service temporarily unavailable, please retry", "SESSION_UNAVAILABLE")
				return
			}
			if err != nil || deletedAt != nil || tokenVersion != claims.TokenVersion {
				clearSessionCookie(w, secure)
				response.Unauthorized(w, "Unauthorized: Token revoked")
				return
			}

			// Refresh only near the end of the short token, and preserve the
			// original session start. Re-signing with a fresh IssuedAt used to
			// reset the absolute 90-day cap on every request.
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
			// Fast path: the actor only matters when a draft-including
			// flag is present. Signed-in visitors browsing the plain
			// public catalog skip the users-table lookup entirely.
			q := r.URL.Query()
			if q.Get("includeInactive") != "true" && q.Get("includeUnpublished") != "true" {
				next.ServeHTTP(w, r)
				return
			}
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
// It is deliberately independent of the JWT TTL: the JWT/cookie TTL bounds
// one token, this bounds the whole session across refreshes. 90 days to
// match long-lived admin sessions; revocation via token_version still kills
// sessions instantly on logout, password change, or role change.
const maxSessionLifetime = 90 * 24 * time.Hour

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
// origin nor the configured frontend origin. Scheme and effective port are
// part of an origin; comparing only Host allowed an HTTP origin to impersonate
// the HTTPS API. SameSite=Strict does not defend against a compromised sibling
// subdomain. Non-browser clients that send no Origin are left alone.
func SameOrigin(frontendURL string) func(http.Handler) http.Handler {
	return SameOriginWith(frontendURL, "overwrite", nil)
}

// SameOriginWith adds the trusted-proxy mode and the DB/static origin policy
// used by CORS, so a secondary allowed frontend can perform cookie mutations.
func SameOriginWith(frontendURL, proxyMode string, allowed func(string) bool) func(http.Handler) http.Handler {
	frontendOrigin, _ := canonicalOrigin(strings.TrimRight(strings.TrimSpace(frontendURL), "/"))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := strings.TrimSpace(r.Header.Get("Origin"))
			if origin == "" {
				next.ServeHTTP(w, r)
				return
			}
			got, ok := canonicalOrigin(origin)
			if !ok {
				response.Forbidden(w, "Forbidden: invalid origin")
				return
			}
			want := requestOrigin(r, proxyMode)
			if got != want && got != frontendOrigin && !(allowed != nil && allowed(origin)) {
				response.Forbidden(w, "Forbidden: cross-origin mutation")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// canonicalOrigin serializes only the origin tuple. Paths, credentials,
// queries and fragments are not valid in an Origin header and fail closed.
func canonicalOrigin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || strings.HasSuffix(u.Host, ":") || u.User != nil || u.Opaque != "" ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.Contains(host, "%") {
		return "", false
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", false
		}
		if (scheme == "http" && n == 80) || (scheme == "https" && n == 443) {
			port = ""
		}
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host, true
}

func requestOrigin(r *http.Request, proxyMode string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if requestip.TrustedPeer(r.RemoteAddr) {
		parts := strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")
		proto := strings.TrimSpace(parts[0])
		if strings.EqualFold(strings.TrimSpace(proxyMode), "append") {
			proto = strings.TrimSpace(parts[len(parts)-1])
		}
		// TLS terminates at a trusted edge. An untrusted client must not be
		// able to upgrade its own apparent origin with this header.
		if strings.EqualFold(proto, "https") {
			scheme = "https"
		}
	}
	origin, _ := canonicalOrigin(scheme + "://" + r.Host)
	return origin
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

// APIKeyAuth validates `Authorization: Bearer <key>`, enforces expiry,
// revocation, exact scopes and optional source CIDRs, and injects an agent
// actor. Usage stamps are throttled to once per minute per key.
// mcpChallenge stamps RFC 6750 WWW-Authenticate guidance on /mcp
// rejections. This server authenticates with scoped API keys, not an
// OAuth authorization server, so there is deliberately NO
// resource_metadata parameter: advertising metadata for an AS that
// does not exist would break conformance clients. The scope parameter
// still gives hosts the least-privilege hint the spec wants.
// 401s ask for agent:read first; tool-level scope denials inside the
// MCP server carry their own precise error. 403s name the route scope.
func mcpChallenge(w http.ResponseWriter, r *http.Request, status int, routeScope string) {
	if strings.TrimSuffix(r.URL.Path, "/") != "/mcp" {
		return
	}
	scope := routeScope
	if status == http.StatusUnauthorized {
		scope = "agent:read"
	}
	w.Header().Set("WWW-Authenticate", `Bearer scope="`+scope+`"`)
}

func APIKeyAuth(pool *pgxpool.Pool, requiredScopes ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			header := r.Header.Get("Authorization")
			if !strings.HasPrefix(header, "Bearer ") {
				mcpChallenge(w, r, http.StatusUnauthorized, "")
				response.Unauthorized(w, "Unauthorized: missing bearer key")
				return
			}
			plain, err := NormalizeAPIKey(strings.TrimPrefix(header, "Bearer "))
			if err != nil {
				mcpChallenge(w, r, http.StatusUnauthorized, "")
				response.Unauthorized(w, "Unauthorized: invalid api key")
				return
			}
			hash := HashAPIKey(plain)
			// CIDR checks and usage/audit stamps must use the same trusted
			// caller identity as rate limiting, never the immediate proxy.
			ip := requestip.ClientIP(r)

			var (
				id         string
				keyHash    string
				scopes     []string
				revokedAt  pgtype.Timestamptz
				expiresAt  time.Time
				lastUsedAt pgtype.Timestamptz
				allowed    []string
			)
			err = pool.QueryRow(r.Context(),
				`SELECT id::text, key_hash, scopes, revoked_at, expires_at,
				        last_used_at, allowed_cidrs
				   FROM api_keys WHERE key_hash = $1`, hash).
				Scan(&id, &keyHash, &scopes, &revokedAt, &expiresAt, &lastUsedAt, &allowed)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				// Transient pool failure: 503, no denial audit (the
				// audit would read as key probing and spam the table).
				slog.ErrorContext(r.Context(), "api key lookup failed (transient)", "error", err)
				response.Fail(w, http.StatusServiceUnavailable, "Service temporarily unavailable, please retry", "AUTH_UNAVAILABLE")
				return
			}
			if err != nil {
				auditAPIKeyDenial(r.Context(), pool, "", hash, ip, "unknown")
				mcpChallenge(w, r, http.StatusUnauthorized, "")
				response.Unauthorized(w, "Unauthorized: unknown api key")
				return
			}
			if revokedAt.Valid {
				auditAPIKeyDenial(r.Context(), pool, id, hash, ip, "revoked")
				mcpChallenge(w, r, http.StatusUnauthorized, "")
				response.Unauthorized(w, "Unauthorized: api key revoked")
				return
			}
			if !time.Now().Before(expiresAt) {
				auditAPIKeyDenial(r.Context(), pool, id, hash, ip, "expired")
				mcpChallenge(w, r, http.StatusUnauthorized, "")
				response.Unauthorized(w, "Unauthorized: api key expired")
				return
			}
			if !apiKeyIPAllowed(allowed, ip) {
				auditAPIKeyDenial(r.Context(), pool, id, hash, ip, "cidr")
				mcpChallenge(w, r, http.StatusUnauthorized, "")
				response.Unauthorized(w, "Unauthorized: api key source not allowed")
				return
			}
			for _, required := range requiredScopes {
				if !apiKeyScopeAllowed(scopes, required, r) {
					auditAPIKeyDenial(r.Context(), pool, id, hash, ip, "scope")
					mcpChallenge(w, r, http.StatusForbidden, required)
					response.Forbidden(w, "Forbidden: api key missing scope "+required)
					return
				}
			}

			// Best-effort usage stamp, at most once a minute per key. The
			// previous per-request UPDATE turned every MCP call into a write.
			if !lastUsedAt.Valid || time.Since(lastUsedAt.Time) >= time.Minute {
				_, _ = pool.Exec(r.Context(),
					`UPDATE api_keys SET last_used_at = now(), last_used_ip = $2
					  WHERE id = $1::uuid
					    AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`,
					id, ip)
			}

			actor := Actor{Type: "agent", APIKeyID: id, Scopes: scopes}
			// Verified identity for per-key rate limiting + request logs:
			// the key id (never the secret) becomes CtxClientID.
			ctx := middleware.SetClientID(r.Context(), "apikey:"+id)
			next.ServeHTTP(w, r.WithContext(WithActor(ctx, actor)))
		})
	}
}

// apiKeyScopeAllowed keeps verb inference for ordinary REST routes. MCP
// tools all arrive over POST, including reads, so /mcp admits any agent
// capability here and mcpserver enforces the scope of each individual tool.
func apiKeyScopeAllowed(scopes []string, required string, r *http.Request) bool {
	if required == "agent" && strings.TrimSuffix(r.URL.Path, "/") == "/mcp" {
		return HasScope(scopes, "agent") || HasScope(scopes, "agent:read") || HasScope(scopes, "agent:write")
	}
	return HasScopeForMethod(scopes, required, r.Method)
}

// apiKeyIPAllowed fails closed on malformed rules or source addresses.
func apiKeyIPAllowed(cidrs []string, remote string) bool {
	if len(cidrs) == 0 {
		return true
	}
	addr, err := netip.ParseAddr(strings.Trim(remote, "[]"))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, raw := range cidrs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "/") {
			allowed, err := netip.ParseAddr(raw)
			if err == nil && allowed.Unmap() == addr {
				return true
			}
			continue
		}
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return false
		}
		if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func auditAPIKeyDenial(ctx context.Context, pool *pgxpool.Pool, id, hash, ip, reason string) {
	target := id
	if target == "" && len(hash) >= 12 {
		target = "hash:" + hash[:12]
	}
	details, _ := json.Marshal(map[string]string{"reason": reason})
	if _, err := pool.Exec(ctx,
		`INSERT INTO audit_logs (actor_type, actor_id, action, target, details, ip_address)
		 VALUES ('AGENT', NULLIF($1,''), 'api_key.denied', $2, $3::jsonb, $4)`,
		id, target, string(details), ip); err != nil {
		slog.Warn("api key denial audit failed", "error", err)
	}
}
