package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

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

// --- branch coverage with a fake tenant querier + fake job ---

type fakeQuerier struct {
	rowVals []any
	rowErr  error
}

type fakeRow struct {
	vals []any
	err  error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i, d := range dest {
		switch d := d.(type) {
		case *string:
			*d = r.vals[i].(string)
		case *int:
			*d = r.vals[i].(int)
		case *[]string:
			*d = r.vals[i].([]string)
		default:
			return errors.New("unexpected scan type")
		}
	}
	return nil
}

func (q fakeQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return fakeRow{vals: q.rowVals, err: q.rowErr}
}

var registerFakeJobOnce sync.Once

func registerFakeJob() {
	registerFakeJobOnce.Do(func() {
		features.RegisterProject("schedtest", "property", features.Feature{
			Name: "reminders",
			Scheduled: func(deps features.BuilderDeps) features.ScheduledFunc {
				return func(ctx context.Context, tenantID string) (any, error) {
					if tenantID != "schedtest" {
						return nil, errors.New("wrong tenant")
					}
					return map[string]any{"sent": 3}, nil
				}
			},
		})
	})
}

func schedCall(t *testing.T, h *Scheduled, slug, name, token string) int {
	t.Helper()
	r := chi.NewRouter()
	r.Post("/v1/internal/scheduled/{slug}/{name}", h.Run)
	srv := httptest.NewServer(r)
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/internal/scheduled/"+slug+"/"+name, nil)
	req.Header.Set("X-Scheduled-Worker-Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestScheduled_TenantBranches(t *testing.T) {
	registerFakeJob()
	const tok = "test-scheduled-token-abcd"
	good := []any{"schedtest", 1000, "project_schedtest", "property", []string{"reminders"}}

	// Inactive/unknown tenant (no row) → 503.
	h := &Scheduled{Pool: fakeQuerier{rowErr: pgx.ErrNoRows}, Token: tok}
	if code := schedCall(t, h, "schedtest", "reminders", tok); code != http.StatusServiceUnavailable {
		t.Fatalf("inactive code=%d want 503", code)
	}
	// Schema mismatch → 403.
	h = &Scheduled{Pool: fakeQuerier{rowVals: []any{"schedtest", 1000, "public", "property", []string{"reminders"}}}, Token: tok}
	if code := schedCall(t, h, "schedtest", "reminders", tok); code != http.StatusForbidden {
		t.Fatalf("schema mismatch code=%d want 403", code)
	}
	// Feature not entitled → 403.
	h = &Scheduled{Pool: fakeQuerier{rowVals: []any{"schedtest", 1000, "project_schedtest", "property", []string{"rooms"}}}, Token: tok}
	if code := schedCall(t, h, "schedtest", "reminders", tok); code != http.StatusForbidden {
		t.Fatalf("feature not enabled code=%d want 403", code)
	}
	// Happy path: tenant valid + job runs → 200.
	h = &Scheduled{Pool: fakeQuerier{rowVals: good}, Token: tok}
	if code := schedCall(t, h, "schedtest", "reminders", tok); code != http.StatusOK {
		t.Fatalf("happy path code=%d want 200", code)
	}
}
