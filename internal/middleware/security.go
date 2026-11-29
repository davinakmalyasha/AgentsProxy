// Security headers for every API response. Pure additive hardening —
// nothing depends on these headers today, so this cannot break clients;
// it only makes sniffing/framing/caching misbehavior harder.
package middleware

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
)

// ForceHTTPS redirects a request that did not arrive over TLS at a trusted
// edge. XFP=https is trusted only from a configured proxy (or Vercel); a
// direct client cannot spoof it. The loopback compose healthcheck is exempted.
//
// allowedHosts is the canonical public-host allowlist. With no explicit list,
// only loopback hosts may receive a redirect: reflecting an arbitrary Host
// header would turn this middleware into an open redirect. Deployments that
// want direct-origin redirects must pass their public API hostname(s).
func ForceHTTPS(allowedHosts ...string) func(http.Handler) http.Handler {
	return ForceHTTPSMode("overwrite", allowedHosts...)
}

// ForceHTTPSMode uses the trusted proxy topology when reading
// X-Forwarded-Proto. In append mode the proxy appends the real hop, so the
// rightmost value is authoritative; the leftmost value is client-controlled.
func ForceHTTPSMode(mode string, allowedHosts ...string) func(http.Handler) http.Handler {
	appendMode := strings.EqualFold(strings.TrimSpace(mode), "append")
	allowed := make(map[string]struct{}, len(allowedHosts))
	for _, raw := range allowedHosts {
		if host, ok := canonicalHTTPSHost(raw); ok {
			allowed[host] = struct{}{}
		}
	}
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
			if trusted && forwardedProtoHTTPS(r.Header.Get("X-Forwarded-Proto"), appendMode) {
				next.ServeHTTP(w, r)
				return
			}
			host, ok := canonicalHTTPSHost(r.Host)
			if !ok {
				http.Error(w, "invalid host", http.StatusBadRequest)
				return
			}
			if len(allowed) == 0 {
				if !loopbackRedirectHost(host) {
					http.Error(w, "HTTPS redirect host is not configured", http.StatusBadRequest)
					return
				}
			} else if _, ok := allowed[host]; !ok {
				http.Error(w, "HTTPS redirect host is not allowed", http.StatusBadRequest)
				return
			}
			requestURI := r.URL.RequestURI()
			if !strings.HasPrefix(requestURI, "/") {
				requestURI = "/"
			}
			http.Redirect(w, r, "https://"+host+requestURI, http.StatusPermanentRedirect)
		})
	}
}

func forwardedProtoHTTPS(raw string, appendMode bool) bool {
	parts := strings.Split(raw, ",")
	if appendMode {
		// The trusted proxy appended its observation; later values are more
		// trustworthy than client-supplied leftmost hops.
		return strings.EqualFold(strings.TrimSpace(parts[len(parts)-1]), "https")
	}
	return strings.EqualFold(strings.TrimSpace(parts[0]), "https")
}

func canonicalHTTPSHost(raw string) (string, bool) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "/\\@?#,%") {
		return "", false
	}
	for _, b := range []byte(raw) {
		if b <= 0x20 || b == 0x7f {
			return "", false
		}
	}
	u, err := url.Parse("https://" + raw)
	if err != nil || u.Host != raw || u.Hostname() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, "%") {
		return "", false
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", false
		}
		if n == 443 {
			port = ""
		}
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return host, true
}

func loopbackRedirectHost(host string) bool {
	ipHost := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		ipHost = h
	}
	if strings.EqualFold(ipHost, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(strings.Trim(ipHost, "[]"))
	return err == nil && ip.Unmap().IsLoopback()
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
