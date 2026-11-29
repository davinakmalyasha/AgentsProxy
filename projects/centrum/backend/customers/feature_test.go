// Customers feature tests: CRUD + visits aggregation + isolation.
//
// DONE: Phase 6 (Centrum migration) / STANDARDS A, D, F
package customers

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
	if _, err := adminPool.Exec(ctx, `DELETE FROM clients WHERE tenant_id IN ('cu-a','cu-b')`); err != nil {
		t.Fatal(err)
	}
	schemaA := testutil.CloneTenantSchema(t, ctx, adminPool, "cu-a")
	schemaB := testutil.CloneTenantSchema(t, ctx, adminPool, "cu-b")
	for _, c := range []struct{ schema, name, tenant, token string }{
		{schemaA, "cu-a", "cu-a", "tok-cu-a"},
		{schemaB, "cu-b", "cu-b", "tok-cu-b"},
	} {
		seedClient(t, ctx, adminPool, c.schema, c.name, c.tenant, c.token, 1000000, "active", "records", "customers")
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

func TestCustomers_CRUD(t *testing.T) {
	h := setup(t)
	resp := doReq(t, h.router, "POST", "/customers", "tok-cu-a",
		`{"name":"Budi","phone":"+6281111"}`)
	if resp.StatusCode != 201 {
		t.Fatalf("create status=%d body=%s", resp.StatusCode, readAll(t, resp))
	}
	m := readJSON(t, resp)
	id, _ := m["id"].(string)
	// Duplicate phone → 409.
	respDup := doReq(t, h.router, "POST", "/customers", "tok-cu-a", `{"name":"Budi2","phone":"+6281111"}`)
	if respDup.StatusCode != 409 {
		t.Errorf("dup phone status=%d want 409", respDup.StatusCode)
	}
	// List shows visits=0.
	resp2 := doReq(t, h.router, "GET", "/customers", "tok-cu-a", "")
	m2 := readJSON(t, resp2)
	items, _ := m2["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items=%d want 1", len(items))
	}
	if v := items[0].(map[string]any)["visits"]; v != float64(0) {
		t.Errorf("visits=%v want 0", v)
	}
	// Get.
	resp3 := doReq(t, h.router, "GET", "/customers/"+id, "tok-cu-a", "")
	if resp3.StatusCode != 200 {
		t.Errorf("get status=%d", resp3.StatusCode)
	}
}

// TestCustomers_VisitsCounted: a confirmed booking with the customer's
// name counts as a visit.
func TestCustomers_VisitsCounted(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	doReq(t, h.router, "POST", "/customers", "tok-cu-a", `{"name":"Alice","phone":"+6282222"}`).Body.Close()
	// Seed a facility + a confirmed booking named Alice.
	var facID string
	if err := h.adminPool.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, type) VALUES ('cu-a','Court 1','badminton') RETURNING id::text`,
		testutil.Table(h.schemaA, "sports_facilities")),
	).Scan(&facID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.adminPool.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, facility_id, date, start_time, end_time, customer_name, status)
		 VALUES ('cu-a',$1::uuid,'2026-09-20','10:00','11:00','Alice','confirmed')`,
		testutil.Table(h.schemaA, "sports_bookings")), facID); err != nil {
		t.Fatal(err)
	}
	resp := doReq(t, h.router, "GET", "/customers", "tok-cu-a", "")
	m := readJSON(t, resp)
	items, _ := m["items"].([]any)
	first := items[0].(map[string]any)
	if first["name"] != "Alice" {
		t.Fatalf("expected Alice, got %v", first["name"])
	}
	if v := first["visits"]; v != float64(1) {
		t.Errorf("visits=%v want 1", v)
	}
}

// TestCustomers_Isolation: B cannot see A's customers.
func TestCustomers_Isolation(t *testing.T) {
	h := setup(t)
	doReq(t, h.router, "POST", "/customers", "tok-cu-a", `{"name":"Budi","phone":"+6281"}`).Body.Close()
	respL := doReq(t, h.router, "GET", "/customers", "tok-cu-b", "")
	mL := readJSON(t, respL)
	items, _ := mL["items"].([]any)
	if len(items) != 0 {
		t.Errorf("B saw %d customers, want 0", len(items))
	}
}

// TestCustomers_TombstoneDelete: DELETE tombstones instead of removing the
// row — getOne 404s, list/top exclude it, patch 404s, but the row survives
// with deleted_at/deleted_by.
func TestCustomers_TombstoneDelete(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	resp := doReq(t, h.router, "POST", "/customers", "tok-cu-a",
		`{"name":"Tomb","phone":"+6289999"}`)
	if resp.StatusCode != 201 {
		t.Fatalf("create status=%d body=%s", resp.StatusCode, readAll(t, resp))
	}
	m := readJSON(t, resp)
	id, _ := m["id"].(string)

	// Delete keeps the 200 {"id","status":"deleted"} contract.
	delResp := doReq(t, h.router, "DELETE", "/customers/"+id, "tok-cu-a", "")
	if delResp.StatusCode != 200 {
		t.Fatalf("delete status=%d body=%s", delResp.StatusCode, readAll(t, delResp))
	}
	dm := readJSON(t, delResp)
	if dm["id"] != id || dm["status"] != "deleted" {
		t.Errorf("delete body=%v want {id,status:deleted}", dm)
	}

	// getOne on the tombstone → 404, exactly as a hard delete read.
	if r := doReq(t, h.router, "GET", "/customers/"+id, "tok-cu-a", ""); r.StatusCode != 404 {
		t.Errorf("get deleted status=%d want 404", r.StatusCode)
		readAll(t, r)
	}
	// Deleted rows can't be edited.
	if r := doReq(t, h.router, "PATCH", "/customers/"+id, "tok-cu-a", `{"notes":"x"}`); r.StatusCode != 404 {
		t.Errorf("patch deleted status=%d want 404", r.StatusCode)
		readAll(t, r)
	}
	// List and top both exclude the row.
	mL := readJSON(t, doReq(t, h.router, "GET", "/customers", "tok-cu-a", ""))
	items, _ := mL["items"].([]any)
	for _, it := range items {
		if it.(map[string]any)["id"] == id {
			t.Error("deleted customer still listed")
		}
	}
	mT := readJSON(t, doReq(t, h.router, "GET", "/customers/top", "tok-cu-a", ""))
	topItems, _ := mT["items"].([]any)
	for _, it := range topItems {
		if it.(map[string]any)["id"] == id {
			t.Error("deleted customer still in top")
		}
	}

	// The row is still in the DB with who/when. Client-token callers
	// carry no staff UserID, so deleted_by is "" — the caller identity,
	// exactly as the payments tombstone stores it.
	var delBy string
	var delAt time.Time
	if err := h.adminPool.QueryRow(ctx, fmt.Sprintf(
		`SELECT deleted_by, deleted_at FROM %s WHERE id=$1::uuid`,
		testutil.Table(h.schemaA, "sports_customers")), id).Scan(&delBy, &delAt); err != nil {
		t.Fatalf("tombstone row missing: %v", err)
	}
	if delAt.IsZero() {
		t.Error("deleted_at not set")
	}
	if delBy != "" {
		t.Errorf("deleted_by=%q want caller identity (empty for client token)", delBy)
	}

	// Second delete finds no live row → 404.
	if r := doReq(t, h.router, "DELETE", "/customers/"+id, "tok-cu-a", ""); r.StatusCode != 404 {
		t.Errorf("re-delete status=%d want 404", r.StatusCode)
		readAll(t, r)
	}
}

// TestCustomers_NoteSetAndClear: PATCH must distinguish an absent notes
// field from an explicit null. A single *string decoded both the same
// way, so {"notes":null} read as "absent" and clearing a note silently
// kept the old text.
func TestCustomers_NoteSetAndClear(t *testing.T) {
	h := setup(t)

	resp := doReq(t, h.router, "POST", "/customers", "tok-cu-a",
		`{"name":"Note Taker","phone":"+6283333","notes":"catatan awal"}`)
	if resp.StatusCode != 201 {
		t.Fatalf("create status=%d body=%s", resp.StatusCode, readAll(t, resp))
	}
	id, _ := readJSON(t, resp)["id"].(string)

	notes := func() string {
		r := doReq(t, h.router, "GET", "/customers/"+id, "tok-cu-a", "")
		if r.StatusCode != 200 {
			t.Fatalf("get status=%d body=%s", r.StatusCode, readAll(t, r))
		}
		n, _ := readJSON(t, r)["notes"].(string)
		return n
	}
	if got := notes(); got != "catatan awal" {
		t.Fatalf("notes=%q want %q after create", got, "catatan awal")
	}

	// Set a new value.
	if r := doReq(t, h.router, "PATCH", "/customers/"+id, "tok-cu-a",
		`{"notes":"catatan baru"}`); r.StatusCode != 200 {
		t.Fatalf("set notes status=%d body=%s", r.StatusCode, readAll(t, r))
	}
	if got := notes(); got != "catatan baru" {
		t.Errorf("notes=%q want %q after PATCH", got, "catatan baru")
	}

	// Explicit null clears it.
	if r := doReq(t, h.router, "PATCH", "/customers/"+id, "tok-cu-a",
		`{"notes":null}`); r.StatusCode != 200 {
		t.Fatalf("clear notes status=%d body=%s", r.StatusCode, readAll(t, r))
	}
	if got := notes(); got != "" {
		t.Errorf("notes=%q want empty after explicit null (clear)", got)
	}

	// Absent notes is not a clear: an unrelated PATCH keeps the note.
	if r := doReq(t, h.router, "PATCH", "/customers/"+id, "tok-cu-a",
		`{"notes":"tetap ada"}`); r.StatusCode != 200 {
		t.Fatalf("re-set notes status=%d body=%s", r.StatusCode, readAll(t, r))
	}
	if r := doReq(t, h.router, "PATCH", "/customers/"+id, "tok-cu-a",
		`{"name":"Note Taker 2"}`); r.StatusCode != 200 {
		t.Fatalf("rename status=%d body=%s", r.StatusCode, readAll(t, r))
	}
	if got := notes(); got != "tetap ada" {
		t.Errorf("notes=%q want %q when the field is absent", got, "tetap ada")
	}
}

// TestCustomers_PhoneFilterBeyondFirstPage: ?phone must narrow the SQL page,
// not the returned list. The connector forwards it; filtering the response
// left a customer beyond the default 200 rows looking like "not found".
func TestCustomers_PhoneFilterBeyondFirstPage(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	table := testutil.Table(h.schemaA, "sports_customers")

	// 205 customers sort before the target, so the target is row 206 and
	// falls outside the default 200-row page.
	if _, err := h.adminPool.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, phone)
		 SELECT 'cu-a', 'AAA ' || lpad(i::text, 3, '0'), '+62811' || lpad(i::text, 7, '0')
		   FROM generate_series(1, 205) AS i`, table)); err != nil {
		t.Fatal(err)
	}
	const targetPhone = "+628990001111"
	var targetID string
	if err := h.adminPool.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, phone)
		 VALUES ('cu-a','ZZZ Target',$1) RETURNING id::text`, table), targetPhone).Scan(&targetID); err != nil {
		t.Fatal(err)
	}

	// Baseline: default page is capped, and the target is not on it.
	base := readJSON(t, doReq(t, h.router, "GET", "/customers", "tok-cu-a", ""))
	items, _ := base["items"].([]any)
	if len(items) != 200 || base["truncated"] != true {
		t.Fatalf("unfiltered items=%d truncated=%v, want 200/true", len(items), base["truncated"])
	}
	for _, it := range items {
		if it.(map[string]any)["id"] == targetID {
			t.Fatal("target on the first page; test does not prove beyond-page filtering")
		}
	}

	// Exact phone finds it without raising the limit.
	mf := readJSON(t, doReq(t, h.router, "GET",
		"/customers?phone="+url.QueryEscape(targetPhone), "tok-cu-a", ""))
	fitems, _ := mf["items"].([]any)
	if len(fitems) != 1 {
		t.Fatalf("filtered items=%d want 1", len(fitems))
	}
	row := fitems[0].(map[string]any)
	if row["id"] != targetID {
		t.Errorf("filtered id=%v want %s", row["id"], targetID)
	}
	if row["phone"] != targetPhone {
		t.Errorf("filtered phone=%v want %s", row["phone"], targetPhone)
	}
	if mf["truncated"] != false {
		t.Errorf("filtered truncated=%v want false", mf["truncated"])
	}

	// A number nobody owns is an empty page, not the unfiltered page.
	mn := readJSON(t, doReq(t, h.router, "GET", "/customers?phone=%2B628990009999", "tok-cu-a", ""))
	if nitems, _ := mn["items"].([]any); len(nitems) != 0 {
		t.Errorf("unknown phone items=%d want 0", len(nitems))
	}
}
