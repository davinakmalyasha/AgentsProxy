package agent

// DB-backed tests for the machine-agent store — the surface MCP tools and
// the REST agent API both sit on. Pins CRUD round-trips, partial updates
// (unset fields untouched), status filters, and not-found behavior.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/db"
)

type fixture struct {
	store  *Store
	pool   *pgxpool.Pool
	ctx    context.Context
	marker string
	leadID int64
	pkgID  int64
	order  string
	wa     string
}

func strp(s string) *string { return &s }
func boolp(b bool) *bool    { return &b }

func testFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping agent store integration test")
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
	m := fmt.Sprintf("ag%d", time.Now().UnixNano())
	f := &fixture{store: NewStore(pool), pool: pool, ctx: ctx, marker: m, wa: "+628" + m[len(m)-9:]}
	if err := pool.QueryRow(ctx, `INSERT INTO leads (name, whatsapp, business_name, message, status)
		VALUES ($1,$2,'Biz','hi','NEW') RETURNING id`, m+" lead", f.wa).Scan(&f.leadID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO packages (name, slug, price)
		VALUES ($1,$2,1000) RETURNING id`, m+" pkg", m+"-pkg").Scan(&f.pkgID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO orders (lead_id, package_id, total_amount, agreed_to_terms_at)
		VALUES ($1,$2,1000,now()) RETURNING id`, f.leadID, f.pkgID).Scan(&f.order); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = pool.Exec(cctx, `DELETE FROM order_activities WHERE order_id = $1`, f.order)
		_, _ = pool.Exec(cctx, `DELETE FROM order_notes WHERE order_id = $1`, f.order)
		_, _ = pool.Exec(cctx, `DELETE FROM order_milestones WHERE order_id = $1`, f.order)
		_, _ = pool.Exec(cctx, `DELETE FROM client_requests WHERE title LIKE '%' || $1 || '%'`, m)
		_, _ = pool.Exec(cctx, `DELETE FROM projects WHERE slug LIKE '%' || $1 || '%'`, m)
		_, _ = pool.Exec(cctx, `DELETE FROM articles WHERE slug LIKE '%' || $1 || '%'`, m)
		_, _ = pool.Exec(cctx, `DELETE FROM orders WHERE id = $1`, f.order)
		_, _ = pool.Exec(cctx, `DELETE FROM leads WHERE id = $1`, f.leadID)
		_, _ = pool.Exec(cctx, `DELETE FROM packages WHERE id = $1`, f.pkgID)
	})
	return f
}

func TestLeadRoundTrip_PartialUpdate(t *testing.T) {
	f := testFixture(t)
	got, err := f.store.GetLead(f.ctx, f.leadID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Whatsapp != f.wa || got.Status != "NEW" {
		t.Fatalf("lead=%+v", got)
	}
	// Partial update: only status changes; name/whatsapp survive.
	upd, err := f.store.UpdateLead(f.ctx, f.leadID, UpdateLeadRequest{Status: strp("CONTACTED")})
	if err != nil {
		t.Fatal(err)
	}
	if upd.Status != "CONTACTED" || upd.Name != got.Name || upd.Whatsapp != f.wa {
		t.Fatalf("partial update clobbered fields: %+v", upd)
	}
	list, err := f.store.ListLeads(f.ctx, "CONTACTED", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range list {
		if l.ID == f.leadID {
			found = true
		}
	}
	if !found {
		t.Fatal("status-filtered list misses updated lead")
	}
	if _, err := f.store.GetLead(f.ctx, 999999999); err == nil {
		t.Fatal("nonexistent lead returned without error")
	}
}

func TestOrderAndMilestoneRoundTrip(t *testing.T) {
	f := testFixture(t)
	o, err := f.store.GetOrder(f.ctx, f.order)
	if err != nil {
		t.Fatal(err)
	}
	if o.LeadID != f.leadID || o.PackageID != f.pkgID {
		t.Fatalf("order joins wrong: %+v", o)
	}
	ms, err := f.store.CreateMilestone(f.ctx, f.order, CreateMilestoneRequest{
		Title: f.marker + " step", Description: strp("d"), NotifyClient: boolp(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if ms.ID == 0 {
		t.Fatal("milestone id zero")
	}
	list, err := f.store.ListMilestones(f.ctx, f.order)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("milestones=%d want 1", len(list))
	}
	upd, err := f.store.UpdateMilestone(f.ctx, ms.ID, UpdateMilestoneRequest{Status: strp("READY")})
	if err != nil {
		t.Fatal(err)
	}
	if upd.Status != "READY" || !strings.Contains(upd.Title, "step") {
		t.Fatalf("milestone update wrong: %+v", upd)
	}
	// Notes + activities append.
	note, err := f.store.CreateNote(f.ctx, f.order, CreateNoteRequest{Content: "hello client", IsPublic: boolp(true)})
	if err != nil {
		t.Fatal(err)
	}
	updNote, err := f.store.UpdateNote(f.ctx, note.ID, UpdateNoteRequest{Content: strp("edited")})
	if err != nil {
		t.Fatal(err)
	}
	if updNote.Content != "edited" {
		t.Fatalf("note update=%+v", updNote)
	}
	act, err := f.store.CreateActivity(f.ctx, f.order, CreateActivityRequest{Type: "NOTE", Message: "did a thing"})
	if err != nil {
		t.Fatal(err)
	}
	if act.ID == 0 {
		t.Fatal("activity id zero")
	}
}

func TestRequestProjectArticleRoundTrips(t *testing.T) {
	f := testFixture(t)
	var reqID int64
	if err := f.pool.QueryRow(f.ctx, `INSERT INTO client_requests (order_id, type, title, body)
		VALUES ($1,'GENERAL',$2,'body') RETURNING id`, f.order, f.marker+" req").Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	r, err := f.store.GetRequest(f.ctx, reqID)
	if err != nil {
		t.Fatal(err)
	}
	upd, err := f.store.UpdateRequest(f.ctx, reqID, UpdateRequestRequest{Status: strp("APPROVED")})
	if err != nil {
		t.Fatal(err)
	}
	if upd.Status != "APPROVED" || upd.Title != r.Title {
		t.Fatalf("request update=%+v", upd)
	}

	var projID int64
	if err := f.pool.QueryRow(f.ctx, `INSERT INTO projects (order_id, title, slug, client_name, category, description, duration)
		VALUES ($1,$2,$3,'Biz','LANDING','d','1w') RETURNING id`, f.order, f.marker+" proj", f.marker+"-proj").Scan(&projID); err != nil {
		t.Fatal(err)
	}
	p, err := f.store.GetProject(f.ctx, projID)
	if err != nil {
		t.Fatal(err)
	}
	featured := true
	pupd, err := f.store.UpdateProject(f.ctx, projID, UpdateProjectRequest{
		TestimonialQuote: strp("great"), IsFeatured: &featured,
	})
	if err != nil {
		t.Fatal(err)
	}
	if pupd.TestimonialQuote == nil || *pupd.TestimonialQuote != "great" || !pupd.IsFeatured {
		t.Fatalf("project update=%+v", pupd)
	}
	_ = p

	a, err := f.store.CreateArticle(f.ctx, CreateArticleRequest{
		Title: f.marker + " post", Slug: f.marker + "-post", Content: "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	aupd, err := f.store.UpdateArticle(f.ctx, a.ID, UpdateArticleRequest{IsPublished: boolp(true)})
	if err != nil {
		t.Fatal(err)
	}
	if !aupd.IsPublished {
		t.Fatal("article publish flag not applied")
	}
	list, err := f.store.ListArticles(f.ctx, false, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, x := range list {
		if x.ID == a.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("published article missing from public list")
	}
	var _ = pgx.ErrNoRows // keep pgx import honest if assertions change
}
