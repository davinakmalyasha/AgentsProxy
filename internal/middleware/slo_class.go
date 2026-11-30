package middleware

import (
	"net/http"
	"regexp"
	"strings"
)

// SLOClass maps a request to the aggregate class used by internal/slo.
//
// Classification is by surface, not by credential, because this runs before
// identity is resolved. That is deliberate: the question the SLO answers is
// "how fast is the staff/project surface" not "who was this user". A GET under
// /v1/p/ is the public landing surface; a write there requires staff/client
// credentials. /healthz is excluded (probe traffic would drown the signal) and
// non-API paths return "".
func SLOClass(r *http.Request) string {
	p := r.URL.Path
	switch {
	case p == "/healthz" || strings.HasPrefix(p, "/healthz/"):
		return ""
	case strings.HasPrefix(p, "/v1/admin/"), p == "/v1/admin":
		return "admin"
	case strings.HasPrefix(p, "/v1/agent/"):
		return "agent"
	case p == "/v1/chat" || p == "/v1/chat/stream":
		return "chat"
	case strings.HasPrefix(p, "/v1/auth/"):
		return "staff"
	case strings.HasPrefix(p, "/v1/reports/"):
		return "staff"
	case strings.HasPrefix(p, "/v1/push/"):
		return "staff"
	case strings.HasPrefix(p, "/v1/p/"):
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			return "public"
		}
		return "staff"
	case strings.HasPrefix(p, "/v1/"):
		return "other"
	}
	return ""
}

// projectSlugRe bounds the /v1/p/<slug> segment before it becomes a Redis
// key prefix or a SQL identifier. Anything else falls back to the global
// aggregate so a hostile path can never create unbounded key cardinality.
var projectSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// SLOProjectClass maps a request to (project, class) for per-project
// telemetry. The project is "" for platform traffic with no project scope
// (recorded in the global aggregate only). Slugs are validated: an invalid
// segment degrades to global-only instead of inventing a series.
func SLOProjectClass(r *http.Request) (project, class string) {
	p := r.URL.Path
	if strings.HasPrefix(p, "/api/v1/") || p == "/api/v1" {
		// DFD agency plane: one project, classified by area below.
		return "dfd-agency", agencyClass(p)
	}
	if strings.HasPrefix(p, "/v1/p/") {
		rest := strings.TrimPrefix(p, "/v1/p/")
		slug := rest
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			slug = rest[:i]
		}
		if !projectSlugRe.MatchString(slug) {
			return "", SLOClass(r)
		}
		return slug, SLOClass(r)
	}
	return "", SLOClass(r)
}

// agencyClass classifies the DFD agency plane with the same class vocabulary
// as the proxy plane. Content routes (editor-accessible) and auth/client
// flows are "staff"; the back-office aggregate surfaces are "admin".
func agencyClass(path string) string {
	rest := strings.TrimPrefix(path, "/api/v1")
	switch {
	case strings.HasPrefix(rest, "/auth/"),
		strings.HasPrefix(rest, "/client/"),
		rest == "/upload",
		strings.HasPrefix(rest, "/upload/"),
		strings.HasPrefix(rest, "/ai/"):
		return "staff"
	default:
		return "admin"
	}
}
