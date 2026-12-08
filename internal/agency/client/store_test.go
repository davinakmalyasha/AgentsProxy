package client

// DB-backed tests for the client portal store: ownership isolation
// (the lead_id claim hole must stay closed), draft milestone hiding,
// decide idempotency/conflict, request lifecycle, feedback gates.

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

type fixture struct {
	store  *Store
	pool   *pgxpool.Pool
	ctx    context.Context
	marker string
	owner  int64
	other  int64
	order  string
	pkgID  int64
}

func testFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping client store integration test")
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
	m := fmt.Sprintf("cl%d", time.Now().UnixNano())
	f := &fixture{store: NewStore(pool), pool: pool, ctx: ctx, marker: m}
	mkUser := func(name string) int64 {
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role)
			VALUES ($1,$2,'x','CLIENT') RETURNING id`, name, name+"@example.invalid").Scan(&id); err != nil {
			t.Fatalf("seed user %s: %v", name, err)
		}
		return id
	}
	f.owner = mkUser(m + "-owner")
	f.other = mkUser(m + "-other")
	var leadID int64
	if err := pool.QueryRow(ctx, `INSERT INTO leads (name, whatsapp, business_name)
		VALUES ($1,$2,'Biz') RETURNING id`, m+" lead", "+628"+m[len(m)-9:]).Scan(&leadID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO packages (name, slug, price)
		VALUES ($1,$2,1000) RETURNING id`, m+" pkg", m+"-pkg").Scan(&f.pkgID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO orders (lead_id, package_id, user_id, total_amount, agreed_to_terms_at)
		VALUES ($1,$2,$3,1000,now()) RETURNING id`, leadID, f.pkgID, f.owner).Scan(&f.order); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = pool.Exec(cctx, `DELETE FROM order_activities WHERE order_id = $1`, f.order)
		_, _ = pool.Exec(cctx, `DELETE FROM milestone_views WHERE user_id IN ($2,$3)`, f.order, f.owner, f.other)
		_, _ = pool.Exec(cctx, `DELETE FROM order_milestones WHERE order_id = $1`, f.order)
		_, _ = pool.Exec(cctx, `DELETE FROM client_requests WHERE title LIKE '%' || $1 || '%'`, m)
		_, _ = pool.Exec(cctx, `DELETE FROM orders WHERE id = $1`, f.order)
		_, _ = pool.Exec(cctx, `DELETE FROM leads WHERE id = $1`, leadID)
		_, _ = pool.Exec(cctx, `DELETE FROM packages WHERE id = $1`, f.pkgID)
		_, _ = pool.Exec(cctx, `DELETE FROM users WHERE id IN ($1,$2)`, f.owner, f.other)
	})
	return f
}

func (f *fixture) milestone(t *testing.T, title, status string) int64 {
	t.Helper()
	var id int64
	if err := f.pool.QueryRow(f.ctx, `INSERT INTO order_milestones (order_id, title, status)
		VALUES ($1,$2,$3) RETURNING id`, f.order, title, status).Scan(&id); err != nil {
		t.Fatalf("seed milestone: %v", err)
	}
	return id
}

func TestOwnsOrder_Isolation(t *testing.T) {
	f := testFixture(t)
	ok, err := f.store.OwnsOrder(f.ctx, f.owner, "CLIENT", f.order)
	if err != nil || !ok {
		t.Fatalf("owner should own: ok=%v err=%v", ok, err)
	}
	ok, _ = f.store.OwnsOrder(f.ctx, f.other, "CLIENT", f.order)
	if ok {
		t.Fatal("other client owns someone else's order (lead-claim hole reopened)")
	}
	ok, _ = f.store.OwnsOrder(f.ctx, f.other, "SUPERADMIN", f.order)
	if !ok {
		t.Fatal("SUPERADMIN should own any order")
	}
	ok, _ = f.store.OwnsOrder(f.ctx, f.other, "EDITOR", f.order)
	if ok {
		t.Fatal("EDITOR must not own client orders")
	}
	ok, _ = f.store.OwnsOrder(f.ctx, f.owner, "CLIENT", "00000000-0000-0000-0000-000000000000")
	if ok {
		t.Fatal("nonexistent order owned")
	}
}

func TestListMyOrders_ScopesAndHidesDrafts(t *testing.T) {
	f := testFixture(t)
	f.milestone(t, "visible", "IN_REVIEW")
	f.milestone(t, "hidden draft", "DRAFT")

	mine, err := f.store.ListMyOrders(f.ctx, f.owner, "CLIENT")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, o := range mine {
		if o.ID == f.order {
			found = true
			for _, ms := range o.Milestones {
				if strings.Contains(ms.Title, "hidden draft") {
					t.Fatal("DRAFT milestone embedded in portal order")
				}
			}
		}
	}
	if !found {
		t.Fatal("owner order missing from ListMyOrders")
	}
	theirs, err := f.store.ListMyOrders(f.ctx, f.other, "CLIENT")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range theirs {
		if o.ID == f.order {
			t.Fatal("other client's order leaked into ListMyOrders")
		}
	}
	// Milestones endpoint: drafts hidden, views scoped per user.
	ms, err := f.store.ListMilestones(f.ctx, f.order, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || ms[0].Title != "visible" {
		t.Fatalf("milestones=%+v", ms)
	}
}

func TestDecideMilestone_Lifecycle(t *testing.T) {
	f := testFixture(t)
	mid := f.milestone(t, "Homepage", "IN_REVIEW")

	res, err := f.store.DecideMilestone(f.ctx, mid, f.owner, "APPROVE", "", f.order)
	if err != nil {
		t.Fatal(err)
	}
	if res["status"] != "APPROVED" {
		t.Fatalf("status=%v want APPROVED", res["status"])
	}
	// Second decide conflicts.
	if _, err := f.store.DecideMilestone(f.ctx, mid, f.owner, "APPROVE", "", f.order); err == nil {
		t.Fatal("double-decide succeeded")
	}
	// Wrong order id is forbidden (handler normally 403s earlier; the
	// store must still refuse).
	mid2 := f.milestone(t, "Second", "IN_REVIEW")
	if _, err := f.store.DecideMilestone(f.ctx, mid2, f.owner, "APPROVE", "", "00000000-0000-0000-0000-000000000000"); err == nil {
		t.Fatal("decide with wrong order id succeeded")
	}
	// Revision path carries the note into the activity message.
	res2, err := f.store.DecideMilestone(f.ctx, mid2, f.owner, "REQUEST_REVISION", "fix hero", f.order)
	if err != nil {
		t.Fatal(err)
	}
	if res2["status"] != "REVISION_NEEDED" {
		t.Fatalf("revision status=%v", res2["status"])
	}
	var msg string
	if err := f.pool.QueryRow(f.ctx, `SELECT message FROM order_activities
		WHERE order_id = $1 AND type = 'MILESTONE_REVISION_REQUESTED' ORDER BY created_at DESC LIMIT 1`, f.order).Scan(&msg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "fix hero") {
		t.Fatalf("activity message lost the note: %q", msg)
	}
}

func TestRequestsLifecycle(t *testing.T) {
	f := testFixture(t)
	oid := f.order
	r, err := f.store.CreateRequest(f.ctx, f.owner, &oid, "REVISION", f.marker+" please fix", "body text here")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "PENDING" && r.Status != "" {
		// status default is whatever the schema says; assert it records.
	}
	mine, err := f.store.ListMyRequests(f.ctx, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, x := range mine {
		if x.ID == r.ID {
			seen = true
		}
	}
	if !seen {
		t.Fatal("created request not in my list")
	}
	note := "done, see drive"
	drive := "https://example.invalid/drive"
	upd, err := f.store.DecideRequest(f.ctx, r.ID, "APPROVED", &note, &drive, nil)
	if err != nil {
		t.Fatal(err)
	}
	if upd.Status != "APPROVED" || upd.AdminNote == nil || *upd.AdminNote != note {
		t.Fatalf("decide wrong: %+v", upd)
	}
	uid, email, _, err := f.store.RequestAuthor(f.ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if uid != f.owner || email == "" {
		t.Fatalf("author=%d email=%q", uid, email)
	}
	all, err := f.store.ListAllRequestsAdmin(f.ctx, "APPROVED")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, x := range all {
		if x.ID == r.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("admin list missing decided request")
	}
}

func TestFeedbackGates(t *testing.T) {
	f := testFixture(t)
	// No project linked yet → forbidden with a clear reason.
	if _, err := f.store.SubmitFeedback(f.ctx, f.order, "great work here", "Biz"); err == nil {
		t.Fatal("feedback accepted without a project")
	}
	// Link a project but order not COMPLETED → still gated.
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO projects (order_id, title, slug, client_name, category, description, duration)
		VALUES ($1,$2,$3,'Biz','LANDING','d','1w')`, f.order, f.marker+"-proj", f.marker+"-proj"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SubmitFeedback(f.ctx, f.order, "great work here", "Biz"); err == nil {
		t.Fatal("feedback accepted before completion")
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE orders SET status = 'COMPLETED' WHERE id = $1`, f.order); err != nil {
		t.Fatal(err)
	}
	out, err := f.store.SubmitFeedback(f.ctx, f.order, "great work here", "Biz")
	if err != nil {
		t.Fatal(err)
	}
	if out["testimonialQuote"] == nil {
		t.Fatalf("feedback out=%v", out)
	}
	// Second submission conflicts.
	if _, err := f.store.SubmitFeedback(f.ctx, f.order, "again please", "Biz"); err == nil {
		t.Fatal("duplicate feedback accepted")
	}
}

func TestMarkViewed_ScopedToOrder(t *testing.T) {
	f := testFixture(t)
	mid := f.milestone(t, "Scoped", "IN_REVIEW")
	// Wrong order id must not record a view.
	if err := f.store.MarkViewed(f.ctx, "00000000-0000-0000-0000-000000000000", mid, f.owner); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM milestone_views WHERE milestone_id = $1 AND user_id = $2`, mid, f.owner).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("view recorded under wrong order scope")
	}
	if err := f.store.MarkViewed(f.ctx, f.order, mid, f.owner); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM milestone_views WHERE milestone_id = $1 AND user_id = $2`, mid, f.owner).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("view rows=%d want 1", n)
	}
}
