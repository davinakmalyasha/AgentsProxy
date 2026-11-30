// Payments feature tests: CRUD + the DB-trigger payment_status recalc
// (unpaid → partial → paid) + isolation.
//
// DONE: Phase 6 (Centrum migration) / STANDARDS A, D, F
package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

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
	adminPool *pgxpool.Pool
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
	if _, err := adminPool.Exec(ctx, `DELETE FROM clients WHERE tenant_id IN ('pay-a','pay-b')`); err != nil {
		t.Fatal(err)
	}
	schemaA := testutil.CloneTenantSchema(t, ctx, adminPool, "pay-a")
	schemaB := testutil.CloneTenantSchema(t, ctx, adminPool, "pay-b")
	for _, c := range []struct{ schema, name, tenant, token string }{
		{schemaA, "pay-a", "pay-a", "tok-pay-a"},
		{schemaB, "pay-b", "pay-b", "tok-pay-b"},
	} {
		seedClient(t, ctx, adminPool, c.schema, c.name, c.tenant, c.token, 1000000, "active", "records", "facilities", "bookings", "payments")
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
	fr := features.BuildProjectRouterForTest("centrum", features.BuilderDeps{
		Pool:  pool,
		Cache: cli,
		Auth:  testutil.NewAuth(adminPool, "pay-a", "pay-b"),
	}, "sports")
	return &harness{router: fr, adminPool: adminPool, rdb: rdb, schemaA: schemaA, schemaB: schemaB}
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

// seedBooking creates a booking (price 100000) for tenant via admin pool.
func seedBooking(t *testing.T, ctx context.Context, admin *pgxpool.Pool, schema, tenant string) (facilityID, bookingID string) {
	t.Helper()
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, type, price_per_hour) VALUES ($1,'Court 1','badminton',50000) RETURNING id::text`,
		testutil.Table(schema, "sports_facilities")),
		tenant).Scan(&facilityID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, facility_id, date, start_time, end_time, customer_name, price)
		 VALUES ($1,$2::uuid,'2026-09-15','18:00','20:00','Alice',100000) RETURNING id::text`,
		testutil.Table(schema, "sports_bookings")),
		tenant, facilityID).Scan(&bookingID); err != nil {
		t.Fatal(err)
	}
	return
}

func bookingStatus(t *testing.T, ctx context.Context, admin *pgxpool.Pool, schema, bookingID string) string {
	t.Helper()
	var s string
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT payment_status FROM %s WHERE id=$1::uuid`,
		testutil.Table(schema, "sports_bookings")), bookingID).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestPayments_RecalcTrigger is THE test: partial → partial, full → paid,
// delete → back to unpaid.
func TestPayments_RecalcTrigger(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, bookingID := seedBooking(t, ctx, h.adminPool, h.schemaA, "pay-a")

	// Pay 40000 of 100000 → partial.
	resp := doReq(t, h.router, "POST", "/payments", "tok-pay-a",
		`{"booking_id":"`+bookingID+`","amount":40000,"method":"cash"}`)
	if resp.StatusCode != 201 {
		t.Fatalf("pay1 status=%d body=%s", resp.StatusCode, readAll(t, resp))
	}
	m := readJSON(t, resp)
	payID, _ := m["id"].(string)
	if s := bookingStatus(t, ctx, h.adminPool, h.schemaA, bookingID); s != "partial" {
		t.Errorf("after 40k: status=%s want partial", s)
	}

	// Pay the remaining 60000 → paid.
	resp2 := doReq(t, h.router, "POST", "/payments", "tok-pay-a",
		`{"booking_id":"`+bookingID+`","amount":60000,"method":"qris"}`)
	if resp2.StatusCode != 201 {
		t.Fatalf("pay2 status=%d", resp2.StatusCode)
	}
	if s := bookingStatus(t, ctx, h.adminPool, h.schemaA, bookingID); s != "paid" {
		t.Errorf("after full: status=%s want paid", s)
	}

	// Delete the 60000 → back to partial.
	resp3 := doReq(t, h.router, "DELETE", "/payments/"+payID, "tok-pay-a", "")
	if resp3.StatusCode != 200 {
		t.Fatalf("del status=%d", resp3.StatusCode)
	}
	if s := bookingStatus(t, ctx, h.adminPool, h.schemaA, bookingID); s != "partial" {
		t.Errorf("after delete: status=%s want partial", s)
	}
	// Tombstone, not gone: getOne 404s, list excludes, row keeps who/when.
	if r := doReq(t, h.router, "GET", "/payments/"+payID, "tok-pay-a", ""); r.StatusCode != 404 {
		t.Errorf("get deleted status=%d want 404", r.StatusCode)
		readAll(t, r)
	}
	mL := readJSON(t, doReq(t, h.router, "GET", "/payments", "tok-pay-a", ""))
	items, _ := mL["items"].([]any)
	for _, it := range items {
		if m, _ := it.(map[string]any); m["id"] == payID {
			t.Error("deleted payment still listed")
		}
	}
	var delBy string
	var delAt time.Time
	if err := h.adminPool.QueryRow(ctx, fmt.Sprintf(
		`SELECT deleted_by, deleted_at FROM %s WHERE id=$1::uuid`,
		testutil.Table(h.schemaA, "sports_payments")), payID).Scan(&delBy, &delAt); err != nil {
		t.Fatalf("tombstone row missing: %v", err)
	}
	if delAt.IsZero() {
		t.Error("deleted_at not set")
	}
}

// TestPayments_Isolation: B cannot see/pay A's booking.
func TestPayments_Isolation(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, bookingID := seedBooking(t, ctx, h.adminPool, h.schemaA, "pay-a")

	resp := doReq(t, h.router, "POST", "/payments", "tok-pay-b",
		`{"booking_id":"`+bookingID+`","amount":10000}`)
	if resp.StatusCode != 404 {
		t.Errorf("B pay on A's booking status=%d want 404", resp.StatusCode)
	}
	// B's list sees nothing.
	respL := doReq(t, h.router, "GET", "/payments", "tok-pay-b", "")
	mL := readJSON(t, respL)
	items, _ := mL["items"].([]any)
	if len(items) != 0 {
		t.Errorf("B saw %d payments, want 0", len(items))
	}
}

// TestPayments_Idempotency: same Idempotency-Key twice → one row, second
// call returns the original id with deduplicated:true. No key → two rows
// (optional phase: absent header behaves exactly as before).
func TestPayments_Idempotency(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, bookingID := seedBooking(t, ctx, h.adminPool, h.schemaA, "pay-a")

	body := `{"booking_id":"` + bookingID + `","amount":25000,"method":"cash"}`
	resp := doReqKey(t, h.router, "POST", "/payments", "tok-pay-a", body, "key-1")
	if resp.StatusCode != 201 {
		t.Fatalf("first status=%d body=%s", resp.StatusCode, readAll(t, resp))
	}
	first := readJSON(t, resp)
	id1, _ := first["id"].(string)

	resp2 := doReqKey(t, h.router, "POST", "/payments", "tok-pay-a", body, "key-1")
	if resp2.StatusCode != 200 {
		t.Fatalf("replay status=%d want 200, body=%s", resp2.StatusCode, readAll(t, resp2))
	}
	second := readJSON(t, resp2)
	if second["id"] != id1 || second["deduplicated"] != true {
		t.Errorf("replay = %v, want same id with deduplicated:true", second)
	}

	var n int
	if err := h.adminPool.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE tenant_id='pay-a'`,
		testutil.Table(h.schemaA, "sports_payments"))).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("payments rows = %d, want 1 (no double charge)", n)
	}

	// Same body, different key → second charge (keys scope dedup).
	resp3 := doReqKey(t, h.router, "POST", "/payments", "tok-pay-a", body, "key-2")
	if resp3.StatusCode != 201 {
		t.Fatalf("new key status=%d body=%s", resp3.StatusCode, readAll(t, resp3))
	}

	// Malformed key → 400.
	resp4 := doReqKey(t, h.router, "POST", "/payments", "tok-pay-a", body, "bad key!!")
	if resp4.StatusCode != 400 {
		t.Errorf("bad key status=%d want 400", resp4.StatusCode)
	}
	readAll(t, resp4)
}

// TestPayments_Balance: staff-safe aggregate for one booking. No rows leak,
// missing/invalid id fails closed, and the math is exact (no tolerance).
func TestPayments_Balance(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, bookingID := seedBooking(t, ctx, h.adminPool, h.schemaA, "pay-a")

	resp := doReq(t, h.router, "GET", "/payments/balance?booking_id="+bookingID, "tok-pay-a", "")
	if resp.StatusCode != 200 {
		t.Fatalf("balance status=%d body=%s", resp.StatusCode, readAll(t, resp))
	}
	m := readJSON(t, resp)
	if m["price"] != 100000.0 || m["paid"] != 0.0 || m["outstanding"] != 100000.0 {
		t.Errorf("initial balance = %v, want price/paid/outstanding 100000/0/100000", m)
	}

	pay := doReq(t, h.router, "POST", "/payments", "tok-pay-a",
		`{"booking_id":"`+bookingID+`","amount":40000,"method":"cash"}`)
	if pay.StatusCode != 201 {
		t.Fatalf("pay status=%d body=%s", pay.StatusCode, readAll(t, pay))
	}
	readAll(t, pay)

	resp2 := doReq(t, h.router, "GET", "/payments/balance?booking_id="+bookingID, "tok-pay-a", "")
	if resp2.StatusCode != 200 {
		t.Fatalf("balance2 status=%d", resp2.StatusCode)
	}
	m2 := readJSON(t, resp2)
	if m2["paid"] != 40000.0 || m2["outstanding"] != 60000.0 {
		t.Errorf("after 40k balance = %v, want paid 40000 outstanding 60000", m2)
	}

	if r := doReq(t, h.router, "GET", "/payments/balance", "tok-pay-a", ""); r.StatusCode != 400 {
		t.Errorf("missing id status=%d want 400", r.StatusCode)
		readAll(t, r)
	}
	if r := doReq(t, h.router, "GET", "/payments/balance?booking_id=zzz", "tok-pay-a", ""); r.StatusCode != 400 {
		t.Errorf("bad id status=%d want 400", r.StatusCode)
		readAll(t, r)
	}
	// Other tenant's booking is not visible.
	_, otherBooking := seedBooking(t, ctx, h.adminPool, h.schemaB, "pay-b")
	if r := doReq(t, h.router, "GET", "/payments/balance?booking_id="+otherBooking, "tok-pay-a", ""); r.StatusCode != 404 {
		t.Errorf("cross-tenant status=%d want 404", r.StatusCode)
		readAll(t, r)
	}
}

// TestPayments_MalformedIDs400: garbage UUIDs fail closed with 400.
func TestPayments_MalformedIDs400(t *testing.T) {
	h := setup(t)
	resp := doReq(t, h.router, "GET", "/payments?booking_id=zzz", "tok-pay-a", "")
	if resp.StatusCode != 400 {
		t.Errorf("list booking_id garbage status=%d want 400", resp.StatusCode)
	}
	readAll(t, resp)
	resp2 := doReq(t, h.router, "POST", "/payments", "tok-pay-a",
		`{"booking_id":"zzz","amount":1000}`)
	if resp2.StatusCode != 400 {
		t.Errorf("create booking_id garbage status=%d want 400", resp2.StatusCode)
	}
	readAll(t, resp2)
}

// TestPayments_Validation: amount <= 0 → 400, bad method → 400.
func TestPayments_Validation(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, bookingID := seedBooking(t, ctx, h.adminPool, h.schemaA, "pay-a")

	resp := doReq(t, h.router, "POST", "/payments", "tok-pay-a",
		`{"booking_id":"`+bookingID+`","amount":0}`)
	if resp.StatusCode != 400 {
		t.Errorf("zero amount status=%d want 400", resp.StatusCode)
	}
	resp2 := doReq(t, h.router, "POST", "/payments", "tok-pay-a",
		`{"booking_id":"`+bookingID+`","amount":1000,"method":"bitcoin"}`)
	if resp2.StatusCode != 400 {
		t.Errorf("bad method status=%d want 400", resp2.StatusCode)
	}
}

// doReqAuth is doReq with an explicit identity header: "session" sets
// X-Session-Token, "client" sets X-Client-Token.
func doReqAuth(t *testing.T, h http.Handler, method, path, kind, token, body string) *http.Response {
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
	switch kind {
	case "session":
		req.Header.Set("X-Session-Token", token)
	case "client":
		req.Header.Set("X-Client-Token", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// TestPayments_RoleMatrix pins the owner-only money surface (deferred
// RBAC tightening): staff (pegawai) lose list/getOne/patch, while client
// tokens keep the documented integration access and create stays open so
// the desk can keep recording payments.
func TestPayments_RoleMatrix(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	testutil.SeedStaffSession(t, ctx, h.adminPool, h.schemaA, "pay-a", "owner@pay.test", "owner", "sess-pay-owner")
	testutil.SeedStaffSession(t, ctx, h.adminPool, h.schemaA, "pay-a", "staff@pay.test", "pegawai", "sess-pay-staff")

	_, bookingID := seedBooking(t, ctx, h.adminPool, h.schemaA, "pay-a")
	created := readJSON(t, doReq(t, h.router, "POST", "/payments", "tok-pay-a",
		`{"booking_id":"`+bookingID+`","amount":10000,"method":"cash"}`))
	payID, _ := created["id"].(string)
	if payID == "" {
		t.Fatal("seed payment failed")
	}

	cases := []struct {
		name, method, path, kind, token, body string
		want                                  int
	}{
		{"list owner", "GET", "/payments", "session", "sess-pay-owner", "", 200},
		{"list pegawai", "GET", "/payments", "session", "sess-pay-staff", "", 403},
		{"list client", "GET", "/payments", "client", "tok-pay-a", "", 200},
		{"get owner", "GET", "/payments/" + payID, "session", "sess-pay-owner", "", 200},
		{"get pegawai", "GET", "/payments/" + payID, "session", "sess-pay-staff", "", 403},
		{"get client", "GET", "/payments/" + payID, "client", "tok-pay-a", "", 200},
		{"patch owner", "PATCH", "/payments/" + payID, "session", "sess-pay-owner", `{"amount":12000}`, 200},
		{"patch pegawai", "PATCH", "/payments/" + payID, "session", "sess-pay-staff", `{"amount":12000}`, 403},
		{"patch client", "PATCH", "/payments/" + payID, "client", "tok-pay-a", `{"amount":12000}`, 200},
		{"create pegawai", "POST", "/payments", "session", "sess-pay-staff",
			`{"booking_id":"` + bookingID + `","amount":1000,"method":"cash"}`, 201},
	}
	for _, tc := range cases {
		resp := doReqAuth(t, h.router, tc.method, tc.path, tc.kind, tc.token, tc.body)
		if resp.StatusCode != tc.want {
			t.Errorf("%s: status=%d want %d body=%s", tc.name, resp.StatusCode, tc.want, readAll(t, resp))
			continue
		}
		resp.Body.Close()
	}
}
