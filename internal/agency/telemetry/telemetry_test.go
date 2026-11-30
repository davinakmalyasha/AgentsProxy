package telemetry

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/db"
)

func testDB(t *testing.T) (*Store, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping telemetry store integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	pool, err := db.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.MigrateAll(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return NewStore(pool, nil), ctx
}

func TestOverviewHasAgency(t *testing.T) {
	s, ctx := testDB(t)
	ov, err := s.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.Projects) == 0 || ov.Projects[0].Slug != "dfd-agency" {
		t.Fatalf("first project should be dfd-agency, got %+v", ov.Projects)
	}
	if ov.Projects[0].Metrics.Orders == nil {
		t.Error("agency metrics should include orders count")
	}
}

func TestDetailGapFilled30Days(t *testing.T) {
	s, ctx := testDB(t)
	d, err := s.Detail(ctx, "dfd-agency", 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Series) != 30 {
		t.Fatalf("expected 30 gap-filled days, got %d", len(d.Series))
	}
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	found := false
	for _, p := range d.Series {
		if p.Day == yesterday {
			found = true
		}
	}
	if !found {
		t.Errorf("series should be gap-filled and include %s", yesterday)
	}
}

func TestDetailUnknownProject(t *testing.T) {
	s, ctx := testDB(t)
	if _, err := s.Detail(ctx, "no-such-thing!", 30); err == nil {
		t.Error("unknown slug should fail")
	}
}

func TestRecentRequestsMergesStored(t *testing.T) {
	s, ctx := testDB(t)
	// Unique slug: the shared e2e database persists rows across runs.
	slug := fmt.Sprintf("probe-%d", time.Now().UnixNano())
	if _, err := s.pool.Exec(ctx, `INSERT INTO public.telemetry_events
		(project_slug, method, path, status, duration_ms, request_id)
		VALUES ($1, 'POST', '/api/v1/orders', 500, 12, 'req-1'),
		       ($1, 'GET', '/api/v1/dashboard', 200, 3, NULL)`, slug); err != nil {
		t.Fatal(err)
	}
	got, err := s.RecentRequests(ctx, slug, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("samples len=%d want 2 stored rows", len(got))
	}
	found500, found200 := false, false
	for _, r := range got {
		if r.Source != "stored" {
			t.Errorf("sample source=%q want stored (ring is empty in test)", r.Source)
		}
		if r.Project != slug {
			t.Errorf("sample project=%q want %q", r.Project, slug)
		}
		if r.Status == 500 && r.RequestID == "req-1" {
			found500 = true
		}
		if r.Status == 200 {
			found200 = true
		}
	}
	if !found500 || !found200 {
		t.Errorf("stored samples missing: 500=%v 200=%v", found500, found200)
	}
	if got, err := s.RecentRequests(ctx, slug, 1); err != nil || len(got) != 2 {
		t.Errorf("limit=1 clamps to min 5, both rows return: len=%d err=%v", len(got), err)
	}
}
