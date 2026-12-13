// Mandatory isolation + authorization tests for the users feature.
// The runtime pool connects as the non-superuser app_runtime role so
// RLS applies — this is how production runs and the only way to catch
// cross-tenant leaks. A custom feature without a passing isolation
// test does not ship.
package pricing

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
	tenantA = "dbpri-a"
	tenantB = "dbpri-b"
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
	seedClient(t, ctx, adminPool, schemaA, tenantA, "tok-dbpri-a")
	seedClient(t, ctx, adminPool, schemaB, tenantB, "tok-dbpri-b")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	tokOwnerA := "sess-pri-a-owner-" + suffix
	tokStaffA := "sess-pri-a-staff-" + suffix
	tokTenantA := "sess-pri-a-tenant-" + suffix
	tokOwnerB := "sess-pri-b-owner-" + suffix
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
		[]string{"records", "settings", "users", "pricing", "availability", "facilities", "leads"}, schema,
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

func seedRoomType(t *testing.T, h *harness, schema, tenant, name string, price int64, sort int, status string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, base_price_idr, status, sort_order)
		 VALUES ($1,$2,$3,$4,$5) RETURNING id::text`,
		testutil.Table(schema, "dblessing_room_types")),
		tenant, name, price, status, sort).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPricing_ListAndStartingPrice(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	seedRoomType(t, h, h.schemaA, tenantA, "Tipe B", 1200000, 2, "active")
	seedRoomType(t, h, h.schemaA, tenantA, "Tipe A", 1800000, 1, "active")
	seedRoomType(t, h, h.schemaA, tenantA, "Tipe Arsip", 500000, 3, "paused")
	// Tombstoned type must not appear.
	var tombID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, base_price_idr, deleted_at)
		 VALUES ($1,'Tipe Hapus',100000, now()) RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_room_types")), tenantA).Scan(&tombID); err != nil {
		t.Fatal(err)
	}

	code, m, raw := doReq(t, h.router, "GET", "/pricing/", reqOpts{client: "tok-dbpri-a"})
	if code != http.StatusOK {
		t.Fatalf("pricing code=%d body=%s", code, raw)
	}
	items, _ := m["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items=%d want 2 (paused+tombstoned excluded) body=%s", len(items), raw)
	}
	first, _ := items[0].(map[string]any)
	if first["name"] != "Tipe A" {
		t.Fatalf("order=%v want Tipe A first (sort_order)", first["name"])
	}
	if m["starting_price_idr"] != float64(1200000) {
		t.Fatalf("starting=%v want 1200000", m["starting_price_idr"])
	}
	// Tenant isolation: B sees none of A's types.
	code, m, _ = doReq(t, h.router, "GET", "/pricing/", reqOpts{client: "tok-dbpri-b"})
	if code != http.StatusOK || len(m["items"].([]any)) != 0 || m["starting_price_idr"] != nil {
		t.Fatalf("B pricing code=%d body=%v", code, m)
	}
	// Staff session path also works.
	code, _, _ = doReq(t, h.router, "GET", "/pricing/", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK {
		t.Fatalf("staff pricing code=%d want 200", code)
	}
}
