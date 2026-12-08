package agency

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// The agency plane must be pure chi: building the router must not panic
// (chi panics on conflicting wildcard patterns at registration), and the
// key mounts from every domain must exist.
func TestRouter_ChiRoutesRegistered(t *testing.T) {
	r := NewRouter(Deps{})
	var paths []string
	if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		paths = append(paths, method+" "+route)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)
	for _, want := range []string{
		"GET /packages",
		"GET /packages/{slug}",
		"GET /projects/{slug}",
		"GET /articles",
		"GET /promos/active",
		"GET /settings",
		"POST /leads",
		"POST /orders",
		"GET /auth/config",
		"POST /auth/login",
		"POST /auth/login/verify",
		"POST /auth/google",
		"POST /auth/register",
		"POST /auth/register/verify",
		"POST /auth/register/resend",
		"GET /auth/me",
		"POST /auth/change-password",
		"GET /users",
		"GET /orders/{id}",
		"PATCH /orders/{segment}/{key}",
		"DELETE /orders/milestones/{id}",
		"GET /hosting",
		"GET /hosting/stats",
		"POST /packages",
		"GET /dashboard",
		"GET /audit",
		"GET /telemetry/overview",
		"GET /telemetry/projects/{slug}",
		"GET /telemetry/projects/{slug}/requests",
		"GET /telemetry/slo",
		"POST /webhooks",
		"GET /client/orders",
		"POST /client/requests",
		"PATCH /client/admin/requests/{id}",
		"GET /agent/leads",
		"POST /agent/email/send",
		"POST /upload",
		"POST /auth/password/forgot",
		"POST /auth/password/reset",
	} {
		found := false
		for _, p := range paths {
			if p == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing agency route %q", want)
		}
	}
}

// Guard-first behavior must hold without a database: malformed/unauthenticated
// requests fail in middleware or validation, before any store call.
func TestRouter_GuardsBeforeStores(t *testing.T) {
	r := NewRouter(Deps{})
	serve := func(method, target string, body string, headers map[string]string) int {
		var reader *strings.Reader
		if body == "" {
			reader = strings.NewReader("")
		} else {
			reader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, reader)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := serve("POST", "/leads", "", nil); code != http.StatusBadRequest {
		t.Errorf("POST /leads empty body = %d, want 400 (no DB hit)", code)
	}
	if code := serve("POST", "/auth/login/verify", `{}`, nil); code != http.StatusBadRequest {
		t.Errorf("POST /auth/login/verify empty = %d, want 400", code)
	}
	if code := serve("POST", "/auth/google", `{"idToken":"x"}`, nil); code != http.StatusServiceUnavailable {
		t.Errorf("POST /auth/google unconfigured = %d, want 503 (no DB hit)", code)
	}
	if code := serve("GET", "/auth/me", "", nil); code != http.StatusUnauthorized {
		t.Errorf("GET /auth/me no cookie = %d, want 401", code)
	}
	if code := serve("POST", "/orders", `{}`, nil); code != http.StatusUnauthorized {
		t.Errorf("POST /orders anonymous = %d, want 401 (login required)", code)
	}
	if code := serve("POST", "/auth/register", `{}`, nil); code != http.StatusServiceUnavailable {
		t.Errorf("POST /auth/register disabled = %d, want 503 (no DB hit)", code)
	}
	if code := serve("GET", "/dashboard", "", nil); code != http.StatusUnauthorized {
		t.Errorf("GET /dashboard no cookie = %d, want 401", code)
	}
	if code := serve("GET", "/users", "", nil); code != http.StatusUnauthorized {
		t.Errorf("GET /users no cookie = %d, want 401", code)
	}
	if code := serve("GET", "/telemetry/overview", "", nil); code != http.StatusUnauthorized {
		t.Errorf("GET /telemetry/overview no cookie = %d, want 401", code)
	}
	if code := serve("GET", "/telemetry/projects/x/requests", "", nil); code != http.StatusUnauthorized {
		t.Errorf("GET /telemetry/projects/x/requests no cookie = %d, want 401", code)
	}
	if code := serve("GET", "/agent/leads", "", nil); code != http.StatusUnauthorized {
		t.Errorf("GET /agent/leads no key = %d, want 401", code)
	}
	if code := serve("GET", "/client/orders", "", nil); code != http.StatusUnauthorized {
		t.Errorf("GET /client/orders no cookie = %d, want 401", code)
	}
}
