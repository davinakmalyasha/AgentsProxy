// Mandatory isolation + CRUD + the double-booking concurrency test
// for the bookings feature. The double-booking test is the proof
// that the exclusion constraint works under real concurrency: two
// requests for the same facility+time can't both win.
//
// DONE: Phase 4 (sports vertical) / STANDARDS A, D, F
package bookings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/davinakmalyasha/agents-proxy/internal/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/cache"
	"github.com/davinakmalyasha/agents-proxy/internal/db"
	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/redisx"
	"github.com/davinakmalyasha/agents-proxy/projects/centrum/backend/testutil"
)

type harness struct {
	router    http.Handler
	pool      *pgxpool.Pool // app role (RLS applies)
	adminPool *pgxpool.Pool // superuser (seeding bypasses RLS)
	rdb       *redis.Client
	schemaA   string
	schemaB   string
}

func setup(t *testing.T) *harness {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	rurl := os.Getenv("TEST_REDIS_URL")
	if dsn == "" || rurl == "" {
		t.Skip("TEST_DATABASE_URL / TEST_REDIS_URL not set — skipping integration test")
	}
	adminDSN := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if adminDSN == "" {
		adminDSN = dsn
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	adminPool, err := db.NewPool(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adminPool.Close)
	testutil.Migrate(t, adminPool)
	if _, err := adminPool.Exec(ctx, `DELETE FROM clients WHERE tenant_id IN ('bk-a','bk-b')`); err != nil {
		t.Fatal(err)
	}
	schemaA := testutil.CloneTenantSchema(t, ctx, adminPool, "bk-a")
	schemaB := testutil.CloneTenantSchema(t, ctx, adminPool, "bk-b")
	seedClient(t, ctx, adminPool, schemaA, "bk-a", "bk-a", "tok-bk-a", 1000000, "active", "records", "facilities", "bookings")
	seedClient(t, ctx, adminPool, schemaB, "bk-b", "bk-b", "tok-bk-b", 1000000, "active", "records", "facilities", "bookings")
	// Pricing rules every booking test needs (RuleFor requires a rule
	// covering the date), seeded into each tenant's own clone.
	for _, tc := range []struct{ schema, tenant string }{{schemaA, "bk-a"}, {schemaB, "bk-b"}} {
		if _, err := adminPool.Exec(ctx, fmt.Sprintf(
			`INSERT INTO %s (tenant_id, valid_from, open_time, close_time, day_start, day_end, price_day, price_evening)
			 VALUES ($1,'2026-01-01','07:00','23:00','07:00','17:00',40000,50000)`,
			testutil.Table(tc.schema, "sports_pricing_rules")), tc.tenant); err != nil {
			t.Fatal(err)
		}
	}

	pool, err := db.NewPool(ctx, toRuntimeDSN(dsn))
	if err != nil {
		t.Fatalf("connect as app: %v", err)
	}
	t.Cleanup(pool.Close)

	rdb, err := redisx.NewClient(ctx, rurl)
	if err != nil {
		t.Fatal(err)
	}
	rdb.FlushDB(ctx)
	t.Cleanup(func() { rdb.Close() })

	cli := &cache.Client{DB: pool, RDB: rdb}
	features.ResetForTest()
	Register()
	fr := features.BuildProjectRouterForTest("centrum", features.BuilderDeps{Pool: pool, Cache: cli}, "sports")
	return &harness{router: fr, pool: pool, adminPool: adminPool, rdb: rdb, schemaA: schemaA, schemaB: schemaB}
}

func toRuntimeDSN(dsn string) string {
	i := strings.Index(dsn, "://")
	if i < 0 {
		return dsn
	}
	rest := dsn[i+3:]
	at := strings.Index(rest, "@")
	if at < 0 {
		return dsn
	}
	return dsn[:i+3] + "app_runtime" + rest[at:]
}

func seedClient(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema, name, tenant, token string, quota int, status string, feats ...string) {
	t.Helper()
	hash := auth.HashToken(token)
	if _, err := pool.Exec(ctx,
		`INSERT INTO clients (name, tenant_id, token_hash, monthly_quota_tokens, status, vertical, features, db_schema)
		 VALUES ($1,$2,$3,$4,$5,'sports',$6,$7)`,
		name, tenant, hash, quota, status, feats, schema,
	); err != nil {
		t.Fatal(err)
	}
}

// seedClientTx is the tx variant used inside a locked setup.
func seedClientTx(t *testing.T, ctx context.Context, tx pgx.Tx, schema, name, tenant, token string, quota int, status string, feats ...string) {
	t.Helper()
	hash := auth.HashToken(token)
	if _, err := tx.Exec(ctx,
		`INSERT INTO clients (name, tenant_id, token_hash, monthly_quota_tokens, status, vertical, features, db_schema)
		 VALUES ($1,$2,$3,$4,$5,'sports',$6,$7)`,
		name, tenant, hash, quota, status, feats, schema,
	); err != nil {
		t.Fatal(err)
	}
}

func seedFacility(t *testing.T, ctx context.Context, admin *pgxpool.Pool, schema, tenant string) string {
	t.Helper()
	var id string
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, type, price_per_hour, open_time, close_time)
		 VALUES ($1,'Court 3','badminton',50000,'06:00','22:00') RETURNING id::text`,
		testutil.Table(schema, "sports_facilities")), tenant).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func doReq(t *testing.T, h http.Handler, method, path, token, body string) *http.Response {
	return doReqKey(t, h, method, path, token, body, "")
}

func doReqKey(t *testing.T, h http.Handler, method, path, token, body, idemKey string) *http.Response {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	var req *http.Request
	if body != "" {
		req, _ = http.NewRequest(method, srv.URL+path, bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req, _ = http.NewRequest(method, srv.URL+path, nil)
	}
	if token != "" {
		req.Header.Set("X-Client-Token", token)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func readJSON(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return m
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b := make([]byte, 4096)
	n, _ := resp.Body.Read(b)
	return string(b[:n])
}

func TestBookings_CRUD(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fac := seedFacility(t, ctx, h.adminPool, h.schemaA, "bk-a")

	// Create
	body := `{"facility_id":"` + fac + `","date":"2026-09-05","start_time":"19:00","end_time":"20:00","customer_name":"Alice","customer_phone":"+628123","price":50000}`
	resp := doReq(t, h.router, "POST", "/bookings", "tok-bk-a", body)
	if resp.StatusCode != 201 {
		t.Fatalf("create status=%d body=%s", resp.StatusCode, readAll(t, resp))
	}
	m := readJSON(t, resp)
	id, _ := m["id"].(string)
	if id == "" {
		t.Fatal("create: no id")
	}
	// List by date
	resp2 := doReq(t, h.router, "GET", "/bookings?date=2026-09-05", "tok-bk-a", "")
	if resp2.StatusCode != 200 {
		t.Fatalf("list status=%d", resp2.StatusCode)
	}
	m2 := readJSON(t, resp2)
	items, _ := m2["items"].([]any)
	if len(items) != 1 {
		t.Errorf("items=%d want 1", len(items))
	}
	// Get one
	resp3 := doReq(t, h.router, "GET", "/bookings/"+id, "tok-bk-a", "")
	if resp3.StatusCode != 200 {
		t.Errorf("get status=%d", resp3.StatusCode)
	}
	// Patch → checked_in
	resp4 := doReq(t, h.router, "PATCH", "/bookings/"+id, "tok-bk-a", `{"status":"checked_in"}`)
	if resp4.StatusCode != 200 {
		t.Errorf("patch status=%d", resp4.StatusCode)
	}
	// Cancel from checked_in must be REFUSED. This state describes a slot
	// that was really played; cancelling it would erase the court event
	// and free an occupied slot. The DELETE used to have no status
	// condition at all, so it silently succeeded here.
	resp5 := doReq(t, h.router, "DELETE", "/bookings/"+id, "tok-bk-a", "")
	if resp5.StatusCode != 409 {
		t.Errorf("delete from checked_in status=%d, want 409; body=%s", resp5.StatusCode, readAll(t, resp5))
	}
	if !strings.Contains(readAll(t, resp5), "cancellable") {
		t.Errorf("409 body should explain the state is not cancellable, got %s", readAll(t, resp5))
	}

	// Cancel from a cancellable state must still work. Use a second
	// booking: `checked_in` can only move to completed/no_show, so the
	// first one cannot be walked back to a cancellable state.
	body2 := `{"facility_id":"` + fac + `","date":"2026-09-05","start_time":"21:00","end_time":"22:00","customer_name":"Alice","price":50000}`
	resp6 := doReq(t, h.router, "POST", "/bookings", "tok-bk-a", body2)
	if resp6.StatusCode != 201 {
		t.Fatalf("create second status=%d body=%s", resp6.StatusCode, readAll(t, resp6))
	}
	id2, _ := readJSON(t, resp6)["id"].(string)
	resp7 := doReq(t, h.router, "DELETE", "/bookings/"+id2, "tok-bk-a", "")
	if resp7.StatusCode != 200 {
		t.Errorf("delete from confirmed status=%d, want 200; body=%s", resp7.StatusCode, readAll(t, resp7))
	}
}

// TestBookings_CancelKeepsTheRow pins that DELETE is a SOFT cancel. A
// hard delete would cascade into the tenant's payments and destroy the ledger
// entry the reports read, so the row must survive.
func TestBookings_CancelKeepsTheRow(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fac := seedFacility(t, ctx, h.adminPool, h.schemaA, "bk-a")

	body := `{"facility_id":"` + fac + `","date":"2026-09-06","start_time":"19:00","end_time":"20:00","customer_name":"Bob","price":50000}`
	resp := doReq(t, h.router, "POST", "/bookings", "tok-bk-a", body)
	if resp.StatusCode != 201 {
		t.Fatalf("create status=%d body=%s", resp.StatusCode, readAll(t, resp))
	}
	id, _ := readJSON(t, resp)["id"].(string)

	if r := doReq(t, h.router, "DELETE", "/bookings/"+id, "tok-bk-a", ""); r.StatusCode != 200 {
		t.Fatalf("delete status=%d body=%s", r.StatusCode, readAll(t, r))
	}

	// Still readable, and its status is 'cancelled' — not gone.
	resp2 := doReq(t, h.router, "GET", "/bookings/"+id, "tok-bk-a", "")
	if resp2.StatusCode != 200 {
		t.Fatalf("booking vanished after cancel: status=%d", resp2.StatusCode)
	}
	if got, _ := readJSON(t, resp2)["status"].(string); got != "cancelled" {
		t.Errorf("status after cancel = %q, want \"cancelled\"", got)
	}

	// Cancelling twice is a conflict, not a silent success.
	if r := doReq(t, h.router, "DELETE", "/bookings/"+id, "tok-bk-a", ""); r.StatusCode != 409 {
		t.Errorf("second cancel status=%d, want 409", r.StatusCode)
	}

	// An unknown id is a 404, distinct from the 409 above.
	if r := doReq(t, h.router, "DELETE", "/bookings/00000000-0000-0000-0000-000000000000", "tok-bk-a", ""); r.StatusCode != 404 {
		t.Errorf("delete unknown status=%d, want 404", r.StatusCode)
	}
}

// TestBookings_BlockedSlot pins that a court block is enforced on the
// write path, not just drawn on the grid.
//
// A "blokir" used to be purely cosmetic: the availability board greyed the
// slot out and nothing stopped anyone booking it, by form, by direct URL,
// or by the chat agent (which INSERTs straight into the table). This
// covers the three cases that were open.
func TestBookings_BlockedSlot(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fac := seedFacility(t, ctx, h.adminPool, h.schemaA, "bk-a")

	// A pricing rule, so create gets past the price step and reaches the
	// block check rather than stopping at ErrNoRule. Seeded in setup; the
	// conflict guard keeps this self-sufficient when run standalone.
	if _, err := h.adminPool.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, valid_from, open_time, close_time, day_start, day_end, price_day, price_evening)
		 VALUES ('bk-a','2026-01-01','07:00','23:00','07:00','17:00',40000,50000)
		 ON CONFLICT (tenant_id, valid_from) DO NOTHING`,
		testutil.Table(h.schemaA, "sports_pricing_rules"))); err != nil {
		t.Fatal(err)
	}

	book := func(date, start, end, name string) *http.Response {
		return doReq(t, h.router, "POST", "/bookings", "tok-bk-a",
			`{"facility_id":"`+fac+`","date":"`+date+`","start_time":"`+start+
				`","end_time":"`+end+`","customer_name":"`+name+`"}`)
	}

	// Block 19:00-21:00 on one date, and 10:00-12:00 across ALL courts on
	// another (facility_id NULL).
	if _, err := h.adminPool.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, facility_id, block_date, start_time, end_time, reason)
		 VALUES ('bk-a',$1,'2026-09-07','19:00','21:00','maintenance')`,
		testutil.Table(h.schemaA, "sports_court_blocks")), fac); err != nil {
		t.Fatal(err)
	}
	if _, err := h.adminPool.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, facility_id, block_date, start_time, end_time, reason)
		 VALUES ('bk-a',NULL,'2026-09-08','10:00','12:00','private event')`,
		testutil.Table(h.schemaA, "sports_court_blocks"))); err != nil {
		t.Fatal(err)
	}

	// Refused, with the reason.
	for _, c := range []struct{ date, start, end, why string }{
		{"2026-09-07", "19:00", "20:00", "fully inside"},
		{"2026-09-07", "19:30", "20:30", "straddling the start"},
		{"2026-09-07", "20:00", "21:00", "straddling the end"},
		{"2026-09-08", "10:30", "11:30", "inside an all-courts block"},
	} {
		resp := book(c.date, c.start, c.end, "Blocked")
		if resp.StatusCode != 409 {
			t.Errorf("%s %s-%s (%s): status %d, want 409; body=%s",
				c.date, c.start, c.end, c.why, resp.StatusCode, readAll(t, resp))
		}
	}

	// Adjacent slots are fine: overlap is half-open, so a block ending at
	// 12:00 must not refuse a booking starting at 12:00. Getting this
	// wrong would make an evening's last slot unbookable.
	for _, c := range []struct{ date, start, end, why string }{
		{"2026-09-07", "18:00", "19:00", "ends as the block starts"},
		{"2026-09-07", "21:00", "22:00", "starts as the block ends"},
		{"2026-09-08", "12:00", "13:00", "after an all-courts block"},
		{"2026-09-08", "08:00", "09:00", "before an all-courts block"},
	} {
		resp := book(c.date, c.start, c.end, "Free")
		if resp.StatusCode != 201 {
			t.Errorf("%s %s-%s (%s): status %d, want 201; body=%s",
				c.date, c.start, c.end, c.why, resp.StatusCode, readAll(t, resp))
		}
	}

	// The database trigger, which is what protects the paths that bypass
	// this handler -- the agent's book_slot INSERTs directly.
	_, err := h.adminPool.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, facility_id, date, start_time, end_time, customer_name, status, price)
		 VALUES ('bk-a',$1,'2026-09-07','19:30','20:30','RawInsert','confirmed',50000)`,
		testutil.Table(h.schemaA, "sports_bookings")), fac)
	if err == nil {
		t.Error("a direct INSERT into a blocked slot should have been refused by the trigger")
	} else if !strings.Contains(err.Error(), "blocked") {
		t.Errorf("trigger error should mention the block, got: %v", err)
	}

	// And a direct INSERT into a free slot still works, so the trigger is
	// not simply refusing everything.
	if _, err := h.adminPool.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, facility_id, date, start_time, end_time, customer_name, status, price)
		 VALUES ('bk-a',$1,'2026-09-07','15:00','16:00','RawFree','confirmed',50000)`,
		testutil.Table(h.schemaA, "sports_bookings")), fac); err != nil {
		t.Errorf("direct INSERT into a free slot was refused: %v", err)
	}
}

// TestBookings_DoubleBooking is THE architecture-proving test: two
// concurrent requests for the same facility + overlapping time →
// exactly one wins, the other gets 409.
func TestBookings_DoubleBooking(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fac := seedFacility(t, ctx, h.adminPool, h.schemaA, "bk-a")

	body := func(name string) string {
		return `{"facility_id":"` + fac + `","date":"2026-09-06","start_time":"18:00","end_time":"19:00","customer_name":"` + name + `"}`
	}

	// Fire both at once (real HTTP concurrency through the whole
	// stack: auth → gate → handler → exclusion constraint).
	var wg sync.WaitGroup
	results := make([]int, 2)
	for i, name := range []string{"Alice", "Bob"} {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			srv := httptest.NewServer(h.router)
			defer srv.Close()
			req, _ := http.NewRequest("POST", srv.URL+"/bookings", bytes.NewReader([]byte(body(name))))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Client-Token", "tok-bk-a")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results[i] = -1
				return
			}
			results[i] = resp.StatusCode
			resp.Body.Close()
		}(i, name)
	}
	wg.Wait()

	// Sort results so we can compare regardless of which won.
	sorted := []int{results[0], results[1]}
	if sorted[0] > sorted[1] {
		sorted[0], sorted[1] = sorted[1], sorted[0]
	}
	if sorted[0] != 201 || sorted[1] != 409 {
		t.Fatalf("expected [201 409], got %v (raw %v)", sorted, results)
	}

	// And the DB has exactly one booking for that slot.
	var n int
	h.adminPool.QueryRow(ctx, fmt.Sprintf(
		`SELECT count(*) FROM %s WHERE tenant_id='bk-a' AND facility_id=$1::uuid AND date='2026-09-06'`,
		testutil.Table(h.schemaA, "sports_bookings")),
		fac).Scan(&n)
	if n != 1 {
		t.Errorf("DB has %d bookings for slot, want 1", n)
	}
}

// TestBookings_TenantIsolation — the mandatory isolation test.
func TestBookings_TenantIsolation(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	facA := seedFacility(t, ctx, h.adminPool, h.schemaA, "bk-a")
	facB := seedFacility(t, ctx, h.adminPool, h.schemaB, "bk-b")

	// A books.
	resp := doReq(t, h.router, "POST", "/bookings", "tok-bk-a",
		`{"facility_id":"`+facA+`","date":"2026-09-07","start_time":"10:00","end_time":"11:00","customer_name":"A"}`)
	m := readJSON(t, resp)
	id, _ := m["id"].(string)

	// B cannot see A's booking.
	respL := doReq(t, h.router, "GET", "/bookings?date=2026-09-07", "tok-bk-b", "")
	mL := readJSON(t, respL)
	items, _ := mL["items"].([]any)
	if len(items) != 0 {
		t.Errorf("B saw %d bookings, want 0", len(items))
	}
	// B cannot get A's by id.
	respG := doReq(t, h.router, "GET", "/bookings/"+id, "tok-bk-b", "")
	if respG.StatusCode != 404 {
		t.Errorf("B get status=%d want 404", respG.StatusCode)
	}
	// B can book the SAME time on B's OWN facility (no cross-tenant interference).
	respB := doReq(t, h.router, "POST", "/bookings", "tok-bk-b",
		`{"facility_id":"`+facB+`","date":"2026-09-07","start_time":"10:00","end_time":"11:00","customer_name":"B"}`)
	if respB.StatusCode != 201 {
		t.Errorf("B own-facility booking status=%d want 201", respB.StatusCode)
	}
}

// TestBookings_ContractMismatch428: a tenant rolled forward past this
// binary fails closed with 428 on the write path — scoped to that tenant,
// no crash, no silent wrong-shape write.
func TestBookings_ContractMismatch428(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fac := seedFacility(t, ctx, h.adminPool, h.schemaA, "bk-a")

	if _, err := h.adminPool.Exec(ctx,
		`INSERT INTO tenant_schema_contracts (tenant_id, feature, version, status)
		 VALUES ('bk-a','bookings',99,'ok')
		 ON CONFLICT (tenant_id, feature) DO UPDATE
		   SET version=EXCLUDED.version, status='ok', applied_at=now(), error = ''`,
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = h.adminPool.Exec(context.Background(),
			`DELETE FROM tenant_schema_contracts WHERE tenant_id='bk-a'`)
	})

	body := `{"facility_id":"` + fac + `","date":"2026-09-05","start_time":"19:00","end_time":"20:00","customer_name":"Zed"}`
	resp := doReq(t, h.router, "POST", "/bookings", "tok-bk-a", body)
	if resp.StatusCode != 428 {
		t.Errorf("future-contract create status=%d want 428 (body=%s)", resp.StatusCode, readAll(t, resp))
	}
	readAll(t, resp)

	// Rollback (row back to v1) serves again immediately.
	if _, err := h.adminPool.Exec(ctx,
		`UPDATE tenant_schema_contracts SET version=1 WHERE tenant_id='bk-a' AND feature='bookings'`); err != nil {
		t.Fatal(err)
	}
	resp2 := doReq(t, h.router, "POST", "/bookings", "tok-bk-a", body)
	if resp2.StatusCode != 201 {
		t.Errorf("rolled-back create status=%d want 201 (body=%s)", resp2.StatusCode, readAll(t, resp2))
	}
	readAll(t, resp2)
}

// TestBookings_MalformedIDs400: garbage UUID filters fail closed with 400,
// never 500 from a ::uuid cast.
func TestBookings_MalformedIDs400(t *testing.T) {
	h := setup(t)
	resp := doReq(t, h.router, "GET", "/bookings?facility_id=not-a-uuid", "tok-bk-a", "")
	if resp.StatusCode != 400 {
		t.Errorf("facility_id garbage status=%d want 400", resp.StatusCode)
	}
	readAll(t, resp)
}

// TestBookings_CreateIdempotency: same Idempotency-Key twice → one row,
// second call returns the original id with deduplicated:true.
func TestBookings_CreateIdempotency(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fac := seedFacility(t, ctx, h.adminPool, h.schemaA, "bk-a")

	body := `{"facility_id":"` + fac + `","date":"2026-09-05","start_time":"19:00","end_time":"20:00","customer_name":"Idem"}`
	resp := doReqKey(t, h.router, "POST", "/bookings", "tok-bk-a", body, "bk-key-1")
	if resp.StatusCode != 201 {
		t.Fatalf("first status=%d body=%s", resp.StatusCode, readAll(t, resp))
	}
	first := readJSON(t, resp)
	resp2 := doReqKey(t, h.router, "POST", "/bookings", "tok-bk-a", body, "bk-key-1")
	if resp2.StatusCode != 200 {
		t.Fatalf("replay status=%d want 200, body=%s", resp2.StatusCode, readAll(t, resp2))
	}
	second := readJSON(t, resp2)
	if second["id"] != first["id"] || second["deduplicated"] != true {
		t.Errorf("replay = %v, want same id with deduplicated:true", second)
	}
	var n int
	if err := h.adminPool.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE tenant_id='bk-a'`,
		testutil.Table(h.schemaA, "sports_bookings"))).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("booking rows = %d, want 1 (no double booking)", n)
	}
}

// TestBookings_CancelWithNote: the union rule — optional note is stored on
// cancel; checked_in is not cancellable (409 names the current status).
func TestBookings_CancelWithNote(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fac := seedFacility(t, ctx, h.adminPool, h.schemaA, "bk-a")

	body := `{"facility_id":"` + fac + `","date":"2026-09-06","start_time":"19:00","end_time":"20:00","customer_name":"Noted"}`
	resp := doReq(t, h.router, "POST", "/bookings", "tok-bk-a", body)
	if resp.StatusCode != 201 {
		t.Fatalf("create status=%d body=%s", resp.StatusCode, readAll(t, resp))
	}
	id, _ := readJSON(t, resp)["id"].(string)

	respD := doReq(t, h.router, "DELETE", "/bookings/"+id+"?note="+url.QueryEscape("uang kembali tunai"), "tok-bk-a", "")
	if respD.StatusCode != 200 {
		t.Fatalf("cancel status=%d body=%s", respD.StatusCode, readAll(t, respD))
	}
	readAll(t, respD)
	var notes string
	if err := h.adminPool.QueryRow(ctx, fmt.Sprintf(
		`SELECT notes FROM %s WHERE id=$1::uuid`,
		testutil.Table(h.schemaA, "sports_bookings")), id).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(notes, "uang kembali tunai") {
		t.Errorf("notes=%q want the cancellation note", notes)
	}

	// checked_in cannot cancel (union rule, both doors).
	resp2 := doReq(t, h.router, "POST", "/bookings", "tok-bk-a",
		`{"facility_id":"`+fac+`","date":"2026-09-06","start_time":"20:00","end_time":"21:00","customer_name":"Played"}`)
	if resp2.StatusCode != 201 {
		t.Fatalf("create2 status=%d body=%s", resp2.StatusCode, readAll(t, resp2))
	}
	id2, _ := readJSON(t, resp2)["id"].(string)
	if _, err := h.adminPool.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET status='checked_in' WHERE id=$1::uuid`,
		testutil.Table(h.schemaA, "sports_bookings")), id2); err != nil {
		t.Fatal(err)
	}
	respC := doReq(t, h.router, "DELETE", "/bookings/"+id2, "tok-bk-a", "")
	if respC.StatusCode != 409 {
		t.Errorf("cancel checked_in status=%d want 409 (body=%s)", respC.StatusCode, readAll(t, respC))
	}
	readAll(t, respC)
}

// TestBookings_ListFiltersBeyondFirstPage: payment_status and
// recurring_series_id are server-side filters. The connector forwards both,
// but the handler dropped them, so the client filtered only the returned
// page and older matching rows read as absent. The filler rows are newer
// than every target, so the targets are unreachable without the SQL filter.
func TestBookings_ListFiltersBeyondFirstPage(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fac := seedFacility(t, ctx, h.adminPool, h.schemaA, "bk-a")
	table := testutil.Table(h.schemaA, "sports_bookings")
	// recurring_series_id is a real FK, so the series row must exist.
	var series string
	if err := h.adminPool.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, facility_id, customer_name, weekday, start_time, end_time, start_date)
		 VALUES ('bk-a',$1::uuid,'Series Target',5,'10:00','11:00','2026-05-01') RETURNING id::text`,
		testutil.Table(h.schemaA, "sports_recurring_series")), fac).Scan(&series); err != nil {
		t.Fatal(err)
	}

	// 510 newer, paid rows fill the default 500-row page.
	if _, err := h.adminPool.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, facility_id, date, start_time, end_time,
		                 customer_name, status, price, payment_status)
		 SELECT 'bk-a', $1::uuid, DATE '2027-01-01' + i,
		        '10:00', '11:00', 'Filler ' || i, 'confirmed', 50000, 'paid'
		   FROM generate_series(1, 510) AS i`, table), fac); err != nil {
		t.Fatal(err)
	}

	insert := func(date, name, status, payment, seriesArg string) string {
		t.Helper()
		var id string
		var err error
		if seriesArg == "" {
			err = h.adminPool.QueryRow(ctx, fmt.Sprintf(
				`INSERT INTO %s (tenant_id, facility_id, date, start_time, end_time,
				                 customer_name, status, price, payment_status)
				 VALUES ('bk-a',$1::uuid,$2,'10:00','11:00',$3,$4,50000,$5)
				 RETURNING id::text`, table),
				fac, date, name, status, payment).Scan(&id)
		} else {
			err = h.adminPool.QueryRow(ctx, fmt.Sprintf(
				`INSERT INTO %s (tenant_id, facility_id, date, start_time, end_time,
				                 customer_name, status, price, payment_status, recurring_series_id)
				 VALUES ('bk-a',$1::uuid,$2,'10:00','11:00',$3,$4,50000,$5,$6::uuid)
				 RETURNING id::text`, table),
				fac, date, name, status, payment, seriesArg).Scan(&id)
		}
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	partialID := insert("2026-05-01", "Target Partial", "confirmed", "partial", series)
	unpaidID := insert("2026-05-02", "Target Unpaid", "confirmed", "unpaid", series)
	paidID := insert("2026-05-03", "Target Paid", "confirmed", "paid", series)
	cancelledID := insert("2026-05-04", "Target Cancelled", "cancelled", "partial", series)

	itemsOf := func(m map[string]any) []any {
		items, _ := m["items"].([]any)
		return items
	}
	idsOf := func(m map[string]any) map[string]bool {
		set := map[string]bool{}
		for _, it := range itemsOf(m) {
			set[it.(map[string]any)["id"].(string)] = true
		}
		return set
	}

	// Baseline: the default page is the 500 newest rows and excludes all
	// targets, so the filter assertions below prove server-side narrowing.
	base := readJSON(t, doReq(t, h.router, "GET", "/bookings", "tok-bk-a", ""))
	if got := len(itemsOf(base)); got != 500 {
		t.Fatalf("unfiltered items=%d want 500", got)
	}
	if base["truncated"] != true {
		t.Errorf("unfiltered truncated=%v want true", base["truncated"])
	}
	for _, id := range []string{partialID, unpaidID, paidID, cancelledID} {
		if idsOf(base)[id] {
			t.Fatalf("target %s on the first page; test does not prove beyond-page filtering", id)
		}
	}

	// CSV payment_status filter: both states match, in SQL.
	m := readJSON(t, doReq(t, h.router, "GET", "/bookings?payment_status=unpaid,partial&limit=10", "tok-bk-a", ""))
	set := idsOf(m)
	if len(itemsOf(m)) != 2 || !set[partialID] || !set[unpaidID] {
		t.Errorf("payment_status=unpaid,partial = %v, want exactly partial+unpaid targets", set)
	}

	// A single value composes with the default status=confirmed, which
	// keeps the cancelled partial row out.
	m1 := readJSON(t, doReq(t, h.router, "GET", "/bookings?payment_status=partial&limit=10", "tok-bk-a", ""))
	if set1 := idsOf(m1); len(itemsOf(m1)) != 1 || !set1[partialID] {
		t.Errorf("payment_status=partial = %v, want only the confirmed partial target", set1)
	}

	// Series filter reaches all of the series' confirmed rows.
	ms := readJSON(t, doReq(t, h.router, "GET", "/bookings?recurring_series_id="+series+"&limit=10", "tok-bk-a", ""))
	setS := idsOf(ms)
	if len(itemsOf(ms)) != 3 || !setS[partialID] || !setS[unpaidID] || !setS[paidID] {
		t.Errorf("recurring_series_id = %v, want the 3 confirmed series rows", setS)
	}
	if setS[cancelledID] {
		t.Error("cancelled series row leaked past the default status filter")
	}

	// limit+1 still detects truncation with filters applied.
	m2 := readJSON(t, doReq(t, h.router, "GET", "/bookings?recurring_series_id="+series+"&limit=2", "tok-bk-a", ""))
	if got := len(itemsOf(m2)); got != 2 || m2["truncated"] != true {
		t.Errorf("series limit=2 items=%d truncated=%v, want 2/true", got, m2["truncated"])
	}
	m3 := readJSON(t, doReq(t, h.router, "GET", "/bookings?recurring_series_id="+series+"&limit=3", "tok-bk-a", ""))
	if got := len(itemsOf(m3)); got != 3 || m3["truncated"] != false {
		t.Errorf("series limit=3 items=%d truncated=%v, want 3/false", got, m3["truncated"])
	}

	// Both filters plus status and a date range compose.
	mc := readJSON(t, doReq(t, h.router, "GET",
		"/bookings?recurring_series_id="+series+"&payment_status=unpaid,partial&status=confirmed&from=2026-05-02&to=2026-05-04",
		"tok-bk-a", ""))
	if setC := idsOf(mc); len(itemsOf(mc)) != 1 || !setC[unpaidID] {
		t.Errorf("combined filters = %v, want only the unpaid target in the range", setC)
	}

	// Explicit cancelled status still reaches the cancelled series row.
	mx := readJSON(t, doReq(t, h.router, "GET",
		"/bookings?recurring_series_id="+series+"&payment_status=partial&status=cancelled",
		"tok-bk-a", ""))
	if setX := idsOf(mx); len(itemsOf(mx)) != 1 || !setX[cancelledID] {
		t.Errorf("combined cancelled filters = %v, want only the cancelled target", setX)
	}
}

// TestBookings_ListFilterValidation: unknown payment states and a malformed
// series id are 400s, never a silently ignored filter or a 500 from ::uuid.
func TestBookings_ListFilterValidation(t *testing.T) {
	h := setup(t)
	for _, tc := range []struct{ name, query string }{
		{"bad payment_status", "payment_status=bogus"},
		{"one bad payment_status in CSV", "payment_status=unpaid,bogus"},
		{"bad recurring_series_id", "recurring_series_id=not-a-uuid"},
	} {
		resp := doReq(t, h.router, "GET", "/bookings?"+tc.query, "tok-bk-a", "")
		if resp.StatusCode != 400 {
			t.Errorf("%s status=%d want 400 (body=%s)", tc.name, resp.StatusCode, readAll(t, resp))
			continue
		}
		readAll(t, resp)
	}
}

// TestBookings_Validation: outside facility hours → 400.
func TestBookings_Validation(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fac := seedFacility(t, ctx, h.adminPool, h.schemaA, "bk-a")

	// Outside open hours (open 06:00, close 22:00).
	resp := doReq(t, h.router, "POST", "/bookings", "tok-bk-a",
		`{"facility_id":"`+fac+`","date":"2026-09-05","start_time":"23:00","end_time":"23:30","customer_name":"x"}`)
	if resp.StatusCode != 400 {
		t.Errorf("outside hours status=%d want 400 (body=%s)", resp.StatusCode, readAll(t, resp))
	}
	// end before start.
	resp2 := doReq(t, h.router, "POST", "/bookings", "tok-bk-a",
		`{"facility_id":"`+fac+`","date":"2026-09-05","start_time":"20:00","end_time":"19:00","customer_name":"x"}`)
	if resp2.StatusCode != 400 {
		t.Errorf("end<start status=%d want 400", resp2.StatusCode)
	}
	// unknown facility.
	resp3 := doReq(t, h.router, "POST", "/bookings", "tok-bk-a",
		`{"facility_id":"00000000-0000-0000-0000-000000000000","date":"2026-09-05","start_time":"10:00","end_time":"11:00","customer_name":"x"}`)
	if resp3.StatusCode != 404 {
		t.Errorf("unknown facility status=%d want 404", resp3.StatusCode)
	}
}
