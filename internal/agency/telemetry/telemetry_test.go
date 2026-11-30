package telemetry

import (
	"context"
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
