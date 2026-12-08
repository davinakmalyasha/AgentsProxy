package content

// DB-backed tests for the public catalog store: draft visibility rules,
// discount filtering, soft-delete invisibility, view counting, settings
// singleton, promo window. These pin the boundary the public site
// depends on — anonymous callers must never see inactive/draft rows.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/db"
)

func testStore(t *testing.T) (*Store, *pgxpool.Pool, context.Context, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping content store integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	pool, err := db.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.MigrateAll(ctx, pool); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("ct%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = pool.Exec(cctx, `DELETE FROM promos WHERE text LIKE '%' || $1 || '%'`, marker)
		_, _ = pool.Exec(cctx, `DELETE FROM articles WHERE slug LIKE '%' || $1 || '%'`, marker)
		_, _ = pool.Exec(cctx, `DELETE FROM projects WHERE slug LIKE '%' || $1 || '%'`, marker)
		_, _ = pool.Exec(cctx, `DELETE FROM packages WHERE slug LIKE '%' || $1 || '%'`, marker)
	})
	return NewStore(pool), pool, ctx, marker
}

func seedPkg(t *testing.T, pool *pgxpool.Pool, ctx context.Context, slug string, price float64, discount any, active bool, sort int, deleted bool) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(ctx, `INSERT INTO packages (name, slug, price, discount_price, features, is_active, sort_order, deleted_at)
		VALUES ($1,$2,$3,$4,'["f"]'::jsonb,$5,$6,CASE WHEN $7 THEN now() END) RETURNING id`,
		slug, slug, price, discount, active, sort, deleted).Scan(&id)
	if err != nil {
		t.Fatalf("seed package %s: %v", slug, err)
	}
	return id
}

func slugsOf(pkgs []Package) []string {
	out := make([]string, len(pkgs))
	for i, p := range pkgs {
		out[i] = p.Slug
	}
	return out
}

func TestListPackages_VisibilityAndFilters(t *testing.T) {
	s, pool, ctx, m := testStore(t)
	a := m + "-active"
	b := m + "-discount"
	seedPkg(t, pool, ctx, a, 100, nil, true, 2, false)
	seedPkg(t, pool, ctx, b, 200, 150, true, 1, false)
	seedPkg(t, pool, ctx, m+"-inactive", 300, nil, false, 0, false)
	seedPkg(t, pool, ctx, m+"-deleted", 400, nil, true, 0, true)

	pub, err := s.ListPackages(ctx, false, false)
	if err != nil {
		t.Fatal(err)
	}
	seen := strings.Join(slugsOf(pub), ",")
	if !strings.Contains(seen, b) || !strings.Contains(seen, a) {
		t.Fatalf("public list missing active packages: %s", seen)
	}
	if strings.Contains(seen, "-inactive") || strings.Contains(seen, "-deleted") {
		t.Fatalf("public list leaks inactive/deleted: %s", seen)
	}
	// sort_order ASC: discount (1) before active (2)
	if strings.Index(seen, b) > strings.Index(seen, a) {
		t.Fatalf("sort order wrong: %s", seen)
	}

	all, err := s.ListPackages(ctx, true, false)
	if err != nil {
		t.Fatal(err)
	}
	seenAll := strings.Join(slugsOf(all), ",")
	if !strings.Contains(seenAll, "-inactive") {
		t.Fatalf("includeInactive=true should include inactive: %s", seenAll)
	}
	if strings.Contains(seenAll, "-deleted") {
		t.Fatalf("includeInactive must still hide soft-deleted: %s", seenAll)
	}

	disc, err := s.ListPackages(ctx, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(disc) == 0 {
		t.Fatal("hasDiscount returned nothing")
	}
	for _, p := range disc {
		if p.DiscountPrice == nil {
			t.Fatalf("hasDiscount leaked non-discount package %s", p.Slug)
		}
	}

	// Slug lookup: inactive/deleted are invisible publicly.
	if _, err := s.GetPackageBySlug(ctx, m+"-inactive"); err == nil {
		t.Fatal("inactive package resolvable by slug")
	}
	got, err := s.GetPackageBySlug(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if got.Price != 200 || got.DiscountPrice == nil || *got.DiscountPrice != 150 {
		t.Fatalf("package money wrong: %+v", got)
	}
}

func TestProjectsAndArticles_ViewBumpAndDraftRules(t *testing.T) {
	s, pool, ctx, m := testStore(t)

	var projID int64
	if err := pool.QueryRow(ctx, `INSERT INTO projects (title, slug, client_name, category, description, duration)
		VALUES ($1,$2,'Acme','LANDING','desc','1w') RETURNING id`, m+" project", m+"-proj").Scan(&projID); err != nil {
		t.Fatal(err)
	}
	p, err := s.GetProjectBySlug(ctx, m+"-proj")
	if err != nil {
		t.Fatal(err)
	}
	if p.ViewsCount != 1 {
		t.Fatalf("project views=%d want 1 after first read", p.ViewsCount)
	}
	p2, err := s.GetProjectBySlug(ctx, m+"-proj")
	if err != nil {
		t.Fatal(err)
	}
	if p2.ViewsCount != 2 {
		t.Fatalf("project views=%d want 2 after second read", p2.ViewsCount)
	}

	// Articles: draft invisible publicly, visible with includeUnpublished.
	if _, err := pool.Exec(ctx, `INSERT INTO articles (title, slug, content, is_published)
		VALUES ($1,$2,'body', false)`, m+" draft", m+"-draft"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO articles (title, slug, content, is_published, published_at)
		VALUES ($1,$2,'body', true, now())`, m+" pub", m+"-pub"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetArticleBySlug(ctx, m+"-draft"); err == nil {
		t.Fatal("draft article resolvable by slug")
	}
	a, err := s.GetArticleBySlug(ctx, m+"-pub")
	if err != nil {
		t.Fatal(err)
	}
	if a.Views != 1 {
		t.Fatalf("article views=%d want 1", a.Views)
	}
	pubList, err := s.ListPublishedArticles(ctx, false, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range pubList {
		if strings.Contains(x.Slug, "-draft") {
			t.Fatal("draft in public article list")
		}
	}
	allList, err := s.ListPublishedArticles(ctx, true, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundDraft := false
	for _, x := range allList {
		if strings.Contains(x.Slug, "-draft") {
			foundDraft = true
		}
	}
	if !foundDraft {
		t.Fatal("includeUnpublished=true did not surface the draft")
	}
}

func TestPromoWindowAndSettingsSingleton(t *testing.T) {
	s, pool, ctx, m := testStore(t)

	if _, err := pool.Exec(ctx, `INSERT INTO promos (text, is_active, start_date, end_date)
		VALUES ($1, true, now() - interval '1 day', now() + interval '1 day')`, m+" live promo"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO promos (text, is_active, end_date)
		VALUES ($1, true, now() - interval '1 day')`, m+" expired promo"); err != nil {
		t.Fatal(err)
	}
	promo, err := s.GetActivePromo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if promo == nil || !strings.Contains(promo.Text, "live promo") {
		t.Fatalf("expected live promo, got %+v", promo)
	}

	// Settings: whatever the migration seed left, reads must not error
	// and fields must round-trip (mutation test lives in admin; here we
	// assert the singleton contract: at most the first row, stable ID).
	st1, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st2, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st1.ID != st2.ID {
		t.Fatalf("settings singleton unstable: %d vs %d", st1.ID, st2.ID)
	}
}
