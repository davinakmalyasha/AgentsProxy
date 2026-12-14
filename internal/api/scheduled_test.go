package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/davinakmalyasha/agents-proxy/internal/features"
)

// Gate-order tests for the scheduled surface. These paths never
// reach tenant lookup, so no DB is needed; the happy path (token +
// registered job + tenant validation) is covered by the dblessing
// reminders feature test (generateForTenant) plus registry tests.
func TestScheduled_Gates(t *testing.T) {
	mk := func(token string, bad map[string]bool) *httptest.Server {
		h := &Scheduled{Deps: features.BuilderDeps{}, Token: token, BadProjects: bad}
		r := chi.NewRouter()
		r.Post("/v1/internal/scheduled/{slug}/{name}", h.Run)
		return httptest.NewServer(r)
	}
	call := func(srv *httptest.Server, slug, name, token string) int {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+"/v1/internal/scheduled/"+slug+"/"+name, nil)
		if token != "" {
			req.Header.Set("X-Scheduled-Worker-Token", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// Empty configured token disables the surface (503), even with a header.
	srv := mk("", nil)
	defer srv.Close()
	if code := call(srv, "dblessing", "reminders", "anything"); code != http.StatusServiceUnavailable {
		t.Fatalf("empty token code=%d want 503", code)
	}

	srv2 := mk("test-scheduled-token-abcd", nil)
	defer srv2.Close()
	if code := call(srv2, "dblessing", "reminders", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("bad token code=%d want 401", code)
	}
	if code := call(srv2, "dblessing", "reminders", ""); code != http.StatusUnauthorized {
		t.Fatalf("missing token code=%d want 401", code)
	}
	// Unknown job name → 404 (registry miss, before any DB work).
	if code := call(srv2, "dblessing", "no-such-job", "test-scheduled-token-abcd"); code != http.StatusNotFound {
		t.Fatalf("unknown job code=%d want 404", code)
	}
	// Unknown project → 404.
	if code := call(srv2, "no-such-project", "reminders", "test-scheduled-token-abcd"); code != http.StatusNotFound {
		t.Fatalf("unknown project code=%d want 404", code)
	}

	// Bad (fenced) project config → 503 even with the right token.
	srv3 := mk("test-scheduled-token-abcd", map[string]bool{"dblessing": true})
	defer srv3.Close()
	if code := call(srv3, "dblessing", "reminders", "test-scheduled-token-abcd"); code != http.StatusServiceUnavailable {
		t.Fatalf("bad project code=%d want 503", code)
	}
}
