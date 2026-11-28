// Security headers for every API response. Pure additive hardening —
// nothing depends on these headers today, so this cannot break clients;
// it only makes sniffing/framing/caching misbehavior harder.
package middleware

import (
	"net/http"
	"strings"

	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
)

// ForceHTTPS redirects a request that did not arrive over TLS at a trusted
// edge. The old implementation only looked for an explicit
// X-Forwarded-Proto=http, so a direct plain-HTTP request without that header
// was served. XFP=https is trusted only from a configured proxy (or Vercel);
// a direct client cannot spoof it. The loopback compose healthcheck is
// exempted so it can still probe /healthz.
func ForceHTTPS() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS != nil {
				next.ServeHTTP(w, r)
				return
			}
			trusted := requestip.TrustedPeer(r.RemoteAddr)
			if r.URL.Path == "/healthz" && trusted {
				next.ServeHTTP(w, r)
				return
			}
			if trusted && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
				next.ServeHTTP(w, r)
				return
			}
			target := "https://" + r.Host + r.URL.RequestURI()
			http.Redirect(w, r, target, http.StatusPermanentRedirect)
		})
	}
}

// SecurityHeaders stamps the hardening headers on every response
// (including OPTIONS short-circuits handled downstream).
//
// hsts must only be true when the deployment is served over HTTPS
// (staging/production, or any Vercel deployment). Sending HSTS from a
// plain-HTTP localhost would poison the developer's browser for
// localhost and is not a valid signal.
func SecurityHeaders(hsts bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
			h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), display-capture=(), fullscreen=(), web-share=()")
			// This is a JSON API. A policy that forbids everything is
			// free defense-in-depth if an error page or future route ever
			// renders HTML: no script, no frame, no base-uri tricks.
			h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
			h.Set("Cross-Origin-Opener-Policy", "same-origin")
			h.Set("Cross-Origin-Resource-Policy", "same-site")
			if hsts {
				h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			}
			// API responses carry tokens/session data + one-time report
			// downloads — never let a shared/browser cache serve them.
			h.Set("Cache-Control", "no-store")
			next.ServeHTTP(w, r)
		})
	}
}
