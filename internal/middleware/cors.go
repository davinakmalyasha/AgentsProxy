// DONE: PRD 7 (CORS from ALLOW_ORIGINS) / STANDARDS A, D
package middleware

import (
	"net/http"
	"strings"
)

// CORSResolving is CORS plus the DB origin registry (migration 058):
// an origin is allowed when it is in the static list OR the resolver
// allows it. A nil resolver degrades exactly to CORS(staticExtra), so
// tests and local dev never need a database. Static entries stay
// exact-only (no suffix interpretation); suffix rules live in the DB.
//
// One evaluation decides the header. The previous implementation set it
// in two nested middlewares with `Set`, so the static layer overwrote a
// DB allow depending on nesting order — correct only by accident.
func CORSResolving(staticExtra []string, res *DBResolver) func(http.Handler) http.Handler {
	wildcard := false
	allowed := make(map[string]struct{}, len(staticExtra))
	for _, o := range staticExtra {
		if o == "*" {
			wildcard = true
			continue
		}
		allowed[o] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Always advertise the dimension, even for a request with no
			// Origin or a disallowed one: a shared cache must never store
			// one caller's ACAO decision and replay it to another.
			addVary(w.Header(), "Origin")
			origin := r.Header.Get("Origin")
			// MCP is a server-to-server bearer surface, never a browser
			// API. Not emitting ACAO keeps a page from reading it even
			// when its origin is allow-listed for the public API.
			if r.URL.Path == "/mcp" || strings.HasPrefix(r.URL.Path, "/mcp/") {
				next.ServeHTTP(w, r)
				return
			}
			if wildcard {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else if origin != "" {
				_, staticOK := allowed[origin]
				if staticOK || (res != nil && res.Allowed(origin)) {
					w.Header().Set("Access-Control-Allow-Origin", origin)
				}
			}
			// A real CORS preflight carries both headers. Answering a
			// bare OPTIONS with 204 bypassed routing, auth, and rate
			// limiting for every path, including disabled mounts.
			if r.Method == http.MethodOptions &&
				origin != "" && r.Header.Get("Access-Control-Request-Method") != "" {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-Client-Token, X-Session-Token, X-MFA-Enrollment-Token, X-Request-ID, X-Idempotency-Key")
				w.Header().Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// CORS emits permissive Access-Control headers from the configured
// allow-list. If "*" is in the list, allows any origin. Credentials
// are always off (per PRD/STANDARDS).
func CORS(allowOrigins []string) func(http.Handler) http.Handler {
	return CORSResolving(allowOrigins, nil)
}
