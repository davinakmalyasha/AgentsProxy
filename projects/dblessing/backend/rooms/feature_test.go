// Mandatory isolation + authorization tests for the users feature.
// The runtime pool connects as the non-superuser app_runtime role so
// RLS applies — this is how production runs and the only way to catch
// cross-tenant leaks. A custom feature without a passing isolation
// test does not ship.
package rooms

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/cache"
	"github.com/davinakmalyasha/agents-proxy/internal/db"
	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/redisx"
	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

type harness struct {
	router  http.Handler
	pool    *pgxpool.Pool
	admin   *pgxpool.Pool
	schemaA string
	schemaB string

	// Session tokens are unique per setup: packages run in parallel
	// against one Redis/DB, and reusing a token string across setups
	// collides in public.staff_sessions (ON CONFLICT keeps the old
	// user_id), which intermittently 401s identity resolution.
	tokOwnerA  string
	tokStaffA  string
	tokTenantA string
	tokOwnerB  string
}

const (
	tenantA = "dbroom-a"
	tenantB = "dbroom-b"
)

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
	if _, err := adminPool.Exec(ctx, `DELETE FROM clients WHERE tenant_id IN ($1,$2)`, tenantA, tenantB); err != nil {
		t.Fatal(err)
	}
	schemaA := testutil.CloneTenantSchema(t, ctx, adminPool, tenantA)
	schemaB := testutil.CloneTenantSchema(t, ctx, adminPool, tenantB)
	seedClient(t, ctx, adminPool, schemaA, tenantA, "tok-dbroom-a")
	seedClient(t, ctx, adminPool, schemaB, tenantB, "tok-dbroom-b")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	tokOwnerA := "sess-room-a-owner-" + suffix
	tokStaffA := "sess-room-a-staff-" + suffix
	tokTenantA := "sess-room-a-tenant-" + suffix
	tokOwnerB := "sess-room-b-owner-" + suffix
	testutil.SeedStaffSession(t, ctx, adminPool, schemaA, tenantA, "owner@a.test", "owner", tokOwnerA)
	testutil.SeedStaffSession(t, ctx, adminPool, schemaA, tenantA, "staff@a.test", "pegawai", tokStaffA)
	testutil.SeedStaffSession(t, ctx, adminPool, schemaA, tenantA, "tenant@a.test", "penyewa", tokTenantA)
	testutil.SeedStaffSession(t, ctx, adminPool, schemaB, tenantB, "owner@b.test", "owner", tokOwnerB)

	pool, err := db.NewPool(ctx, toRuntimeDSN(dsn))
	if err != nil {
		t.Fatalf("connect as app_runtime: %v", err)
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
	fr := features.BuildProjectRouterForTest("dblessing", features.BuilderDeps{
		Pool: pool, Cache: cli, Auth: testutil.NewAuth(adminPool, tenantA, tenantB),
	}, "property")
	return &harness{router: fr, pool: pool, admin: adminPool, schemaA: schemaA, schemaB: schemaB, tokOwnerA: tokOwnerA, tokStaffA: tokStaffA, tokTenantA: tokTenantA, tokOwnerB: tokOwnerB}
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

func seedClient(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema, tenant, token string) {
	t.Helper()
	if _, err := pool.Exec(ctx,
		`INSERT INTO clients (name, tenant_id, token_hash, monthly_quota_tokens, status, vertical, features, db_schema)
		 VALUES ($1,$2,$3,$4,'active','property',$5,$6)`,
		tenant, tenant, auth.HashToken(token), 1000000,
		[]string{"records", "settings", "users", "pricing", "availability", "facilities", "leads", "rooms", "tenants"}, schema,
	); err != nil {
		t.Fatal(err)
	}
}

type reqOpts struct {
	session string // X-Session-Token
	client  string // X-Client-Token
	body    string
}

func doReq(t *testing.T, h http.Handler, method, path string, o reqOpts) (int, map[string]any, string) {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	var rdr io.Reader
	if o.body != "" {
		rdr = bytes.NewReader([]byte(o.body))
	}
	req, _ := http.NewRequest(method, srv.URL+path, rdr)
	if o.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if o.session != "" {
		req.Header.Set("X-Session-Token", o.session)
	}
	if o.client != "" {
		req.Header.Set("X-Client-Token", o.client)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

func createTypeViaAPI(t *testing.T, h *harness, session, name string, price int64) map[string]any {
	t.Helper()
	code, m, raw := doReq(t, h.router, "POST", "/rooms/types", reqOpts{
		session: session,
		body:    fmt.Sprintf(`{"name":%q,"base_price_idr":%d,"capacity":2}`, name, price),
	})
	if code != http.StatusCreated {
		t.Fatalf("create type code=%d body=%s", code, raw)
	}
	return m
}

func TestRooms_TypesLifecycle(t *testing.T) {
	h := setup(t)
	ctx := context.Background()

	created := createTypeViaAPI(t, h, h.tokOwnerA, "Tipe A", 1800000)
	typeID, _ := created["id"].(string)
	if typeID == "" {
		t.Fatalf("no type id: %v", created)
	}
	// Price history seeded at creation.
	var hist int
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE room_type_id=$1::uuid`,
		testutil.Table(h.schemaA, "dblessing_room_price_history")), typeID).Scan(&hist); err != nil {
		t.Fatal(err)
	}
	if hist != 1 {
		t.Fatalf("price history rows=%d want 1", hist)
	}
	// Pegawai cannot create types (owner+step-up tier).
	code, _, _ := doReq(t, h.router, "POST", "/rooms/types", reqOpts{session: h.tokStaffA,
		body: `{"name":"Tipe X","base_price_idr":1000}`})
	if code != http.StatusForbidden {
		t.Fatalf("staff create type code=%d want 403", code)
	}
	// Owner patches price: mirror + history row appended.
	code, m, raw := doReq(t, h.router, "PATCH", "/rooms/types/"+typeID, reqOpts{session: h.tokOwnerA,
		body: `{"base_price_idr":1950000}`})
	if code != http.StatusOK || m["base_price_idr"] != float64(1950000) {
		t.Fatalf("patch price code=%d body=%s", code, raw)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE room_type_id=$1::uuid`,
		testutil.Table(h.schemaA, "dblessing_room_price_history")), typeID).Scan(&hist); err != nil {
		t.Fatal(err)
	}
	// Same-day patch updates today's history row in place (one row
	// per effective date); a future-dated patch appends a new row.
	if hist != 1 {
		t.Fatalf("price history after same-day patch=%d want 1", hist)
	}
	code, _, raw = doReq(t, h.router, "PATCH", "/rooms/types/"+typeID, reqOpts{session: h.tokOwnerA,
		body: `{"base_price_idr":2000000,"effective_from":"2027-01-01"}`})
	if code != http.StatusOK {
		t.Fatalf("future-dated patch code=%d body=%s", code, raw)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE room_type_id=$1::uuid`,
		testutil.Table(h.schemaA, "dblessing_room_price_history")), typeID).Scan(&hist); err != nil {
		t.Fatal(err)
	}
	if hist != 2 {
		t.Fatalf("price history after future patch=%d want 2", hist)
	}
	// Delete blocked once a unit references the type.
	code, _, raw = doReq(t, h.router, "POST", "/rooms/units", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"room_type_id":%q,"floor":1,"room_number":"101"}`, typeID)})
	if code != http.StatusCreated {
		t.Fatalf("create unit code=%d body=%s", code, raw)
	}
	code, _, _ = doReq(t, h.router, "DELETE", "/rooms/types/"+typeID, reqOpts{session: h.tokOwnerA})
	if code != http.StatusConflict {
		t.Fatalf("delete type in use code=%d want 409", code)
	}
	// Negative price rejected.
	other := createTypeViaAPI(t, h, h.tokOwnerA, "Tipe B", 1200000)
	oid, _ := other["id"].(string)
	code, _, _ = doReq(t, h.router, "PATCH", "/rooms/types/"+oid, reqOpts{session: h.tokOwnerA,
		body: `{"base_price_idr":-5}`})
	if code != http.StatusBadRequest {
		t.Fatalf("negative price code=%d want 400", code)
	}
	// Delete the unused type: tombstone, disappears from list.
	code, _, raw = doReq(t, h.router, "DELETE", "/rooms/types/"+oid, reqOpts{session: h.tokOwnerA})
	if code != http.StatusOK {
		t.Fatalf("delete type code=%d body=%s", code, raw)
	}
	code, m, _ = doReq(t, h.router, "GET", "/rooms/types", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("list after delete code=%d total=%v want 1", code, m["total"])
	}
}

func TestRooms_UnitsLifecycle(t *testing.T) {
	h := setup(t)
	typ := createTypeViaAPI(t, h, h.tokOwnerA, "Tipe A", 1800000)
	typeID, _ := typ["id"].(string)

	code, m, raw := doReq(t, h.router, "POST", "/rooms/units", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"room_type_id":%q,"floor":1,"room_number":"101"}`, typeID)})
	if code != http.StatusCreated {
		t.Fatalf("create unit code=%d body=%s", code, raw)
	}
	unitID, _ := m["id"].(string)
	if m["status"] != "vacant" || m["type_name"] != "Tipe A" {
		t.Fatalf("unit=%v", m)
	}
	// Duplicate live floor+number -> 409.
	code, _, _ = doReq(t, h.router, "POST", "/rooms/units", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"room_type_id":%q,"floor":1,"room_number":"101"}`, typeID)})
	if code != http.StatusConflict {
		t.Fatalf("duplicate unit code=%d want 409", code)
	}
	// Unknown type -> 400.
	code, _, _ = doReq(t, h.router, "POST", "/rooms/units", reqOpts{session: h.tokStaffA,
		body: `{"room_type_id":"00000000-0000-0000-0000-000000000999","floor":1,"room_number":"102"}`})
	if code != http.StatusBadRequest {
		t.Fatalf("unknown type code=%d want 400", code)
	}
	// Penyewa cannot read units.
	code, m, raw = doReq(t, h.router, "GET", "/rooms/units", reqOpts{session: h.tokTenantA})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa units code=%d want 403", code)
	}
	if c, _ := m["code"].(string); c == "" {
		t.Fatalf("penyewa units missing error code body=%s", raw)
	}
	// vacant -> maintenance ok; maintenance -> occupied rejected.
	code, _, raw = doReq(t, h.router, "PATCH", "/rooms/units/"+unitID, reqOpts{session: h.tokStaffA,
		body: `{"status":"maintenance"}`})
	if code != http.StatusOK {
		t.Fatalf("to maintenance code=%d body=%s", code, raw)
	}
	code, _, _ = doReq(t, h.router, "PATCH", "/rooms/units/"+unitID, reqOpts{session: h.tokStaffA,
		body: `{"status":"occupied"}`})
	if code != http.StatusBadRequest {
		t.Fatalf("direct occupied code=%d want 400", code)
	}
	// maintenance -> vacant ok; delete tombstones; number reusable.
	code, _, _ = doReq(t, h.router, "PATCH", "/rooms/units/"+unitID, reqOpts{session: h.tokStaffA,
		body: `{"status":"vacant"}`})
	if code != http.StatusOK {
		t.Fatalf("back to vacant code=%d", code)
	}
	// Delete unit is owner+step-up now: pegawai denied, owner ok.
	code, _, _ = doReq(t, h.router, "DELETE", "/rooms/units/"+unitID, reqOpts{session: h.tokStaffA})
	if code != http.StatusForbidden {
		t.Fatalf("pegawai delete unit code=%d want 403", code)
	}
	code, _, raw = doReq(t, h.router, "DELETE", "/rooms/units/"+unitID, reqOpts{session: h.tokOwnerA})
	if code != http.StatusOK {
		t.Fatalf("owner delete unit code=%d body=%s", code, raw)
	}
	code, _, raw = doReq(t, h.router, "POST", "/rooms/units", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"room_type_id":%q,"floor":1,"room_number":"101"}`, typeID)})
	if code != http.StatusCreated {
		t.Fatalf("reuse number code=%d body=%s want 201", code, raw)
	}
	// Isolation: B sees no units.
	code, m, _ = doReq(t, h.router, "GET", "/rooms/units", reqOpts{session: h.tokOwnerB})
	if code != http.StatusOK || m["total"] != float64(0) {
		t.Fatalf("B units code=%d total=%v want 0", code, m["total"])
	}
}

func TestRooms_NegativeRoleGates(t *testing.T) {
	h := setup(t)
	typ := createTypeViaAPI(t, h, h.tokOwnerA, "Tipe A", 1800000)
	typeID, _ := typ["id"].(string)

	checkForbidden := func(name, method, path string, o reqOpts) {
		t.Helper()
		code, m, raw := doReq(t, h.router, method, path, o)
		if code != http.StatusForbidden {
			t.Fatalf("%s code=%d body=%s want 403", name, code, raw)
		}
		if c, _ := m["code"].(string); c == "" {
			t.Fatalf("%s missing error code body=%s", name, raw)
		}
	}

	// Type mutations are owner+step-up only.
	checkForbidden("pegawai patch type", "PATCH", "/rooms/types/"+typeID,
		reqOpts{session: h.tokStaffA, body: `{"base_price_idr":1900000}`})
	checkForbidden("pegawai delete type", "DELETE", "/rooms/types/"+typeID,
		reqOpts{session: h.tokStaffA})

	// Reads are staff-session only: penyewa and client tokens are refused.
	checkForbidden("penyewa list types", "GET", "/rooms/types",
		reqOpts{session: h.tokTenantA})
	checkForbidden("client list types", "GET", "/rooms/types",
		reqOpts{client: "tok-dbroom-a"})
}
