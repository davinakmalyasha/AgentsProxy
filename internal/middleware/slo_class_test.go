package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSLOClass(t *testing.T) {
	cases := []struct {
		method, path, want string
	}{
		{http.MethodGet, "/healthz", ""},
		{http.MethodGet, "/v1/admin/clients", "admin"},
		{http.MethodGet, "/v1/admin/slo", "admin"},
		{http.MethodPost, "/v1/admin/clients", "admin"},
		{http.MethodPost, "/v1/agent/chat", "agent"},
		{http.MethodPost, "/v1/agent/client-chat", "agent"},
		{http.MethodPost, "/v1/chat", "chat"},
		{http.MethodPost, "/v1/chat/stream", "chat"},
		{http.MethodPost, "/v1/auth/login", "staff"},
		{http.MethodGet, "/v1/reports/jobs/abc", "staff"},
		{http.MethodPost, "/v1/push/subscriptions", "staff"},
		{http.MethodGet, "/v1/p/centrum/availability", "public"},
		{http.MethodHead, "/v1/p/centrum/facilities", "public"},
		{http.MethodPost, "/v1/p/centrum/records", "staff"},
		{http.MethodPatch, "/v1/p/centrum/records/abc", "staff"},
		{http.MethodGet, "/v1/sports/records", "other"},
		{http.MethodGet, "/static/app.js", ""},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, nil)
		if got := SLOClass(req); got != c.want {
			t.Errorf("SLOClass(%s %s)=%q want %q", c.method, c.path, got, c.want)
		}
	}
}

func TestSLOProjectClass(t *testing.T) {
	cases := []struct {
		method, path, project, class string
	}{
		{http.MethodGet, "/healthz", "", ""},
		// Platform plane: project-scoped proxy traffic.
		{http.MethodGet, "/v1/p/centrum/availability", "centrum", "public"},
		{http.MethodPost, "/v1/p/centrum/records", "centrum", "staff"},
		{http.MethodGet, "/v1/admin/clients", "", "admin"},
		{http.MethodPost, "/v1/agent/chat", "", "agent"},
		// Hostile slug: global only, never a new series.
		{http.MethodGet, "/v1/p/../availability", "", "public"},
		{http.MethodGet, "/v1/p//availability", "", "public"},
		// Agency plane: one project, area-classified.
		{http.MethodPost, "/api/v1/auth/login", "dfd-agency", "staff"},
		{http.MethodPost, "/api/v1/auth/google", "dfd-agency", "staff"},
		{http.MethodGet, "/api/v1/dashboard", "dfd-agency", "admin"},
		{http.MethodGet, "/api/v1/audit", "dfd-agency", "admin"},
		{http.MethodGet, "/api/v1/telemetry/overview", "dfd-agency", "admin"},
		{http.MethodGet, "/api/v1/users", "dfd-agency", "admin"},
		{http.MethodGet, "/api/v1/orders", "dfd-agency", "admin"},
		{http.MethodGet, "/api/v1/leads", "dfd-agency", "admin"},
		{http.MethodGet, "/api/v1/hosting/stats", "dfd-agency", "admin"},
		{http.MethodGet, "/api/v1/client/orders", "dfd-agency", "staff"},
		{http.MethodPost, "/api/v1/packages", "dfd-agency", "admin"},
		{http.MethodPost, "/api/v1/upload", "dfd-agency", "staff"},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, nil)
		if project, class := SLOProjectClass(req); project != c.project || class != c.class {
			t.Errorf("SLOProjectClass(%s %s)=(%q,%q) want (%q,%q)",
				c.method, c.path, project, class, c.project, c.class)
		}
	}
}
