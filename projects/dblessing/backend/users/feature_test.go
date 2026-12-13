// Mandatory isolation + authorization tests for the users feature.
// The runtime pool connects as the non-superuser app_runtime role so
// RLS applies — this is how production runs and the only way to catch
// cross-tenant leaks. A custom feature without a passing isolation
// test does not ship.
package users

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
	tenantA = "dbusr-a"
	tenantB = "dbusr-b"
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
	seedClient(t, ctx, adminPool, schemaA, tenantA, "tok-dbusr-a")
	seedClient(t, ctx, adminPool, schemaB, tenantB, "tok-dbusr-b")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	tokOwnerA := "sess-usr-a-owner-" + suffix
	tokStaffA := "sess-usr-a-staff-" + suffix
	tokTenantA := "sess-usr-a-tenant-" + suffix
	tokOwnerB := "sess-usr-b-owner-" + suffix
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
		[]string{"records", "users", "settings"}, schema,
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

func TestUsers_CreatePenyewaByOwner(t *testing.T) {
	h := setup(t)
	code, m, raw := doReq(t, h.router, "POST", "/users", reqOpts{
		session: h.tokOwnerA,
		body:    `{"email":"New@A.Test","password":"sekret123","full_name":"Penghuni Baru","phone":"0812"}`,
	})
	if code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", code, raw)
	}
	if m["role"] != "penyewa" || m["email"] != "new@a.test" {
		t.Fatalf("created=%v", m)
	}
	if _, leaked := m["password_hash"]; leaked {
		t.Fatalf("password_hash leaked in response: %v", m)
	}
	// Duplicate (case-insensitive via provider normalization) -> 409.
	code, _, raw = doReq(t, h.router, "POST", "/users", reqOpts{
		session: h.tokOwnerA,
		body:    `{"email":"new@a.test","password":"sekret123","full_name":"Dup"}`,
	})
	if code != http.StatusConflict {
		t.Fatalf("duplicate status=%d body=%s want 409", code, raw)
	}
	// Audit row written.
	ctx := context.Background()
	var n int
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE action='user.create' AND entity_id=$1`,
		testutil.Table(h.schemaA, "dblessing_audit_log")), m["id"]).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("audit rows=%d want 1", n)
	}
}

func TestUsers_CreateGuards(t *testing.T) {
	h := setup(t)
	cases := []struct {
		name string
		opts reqOpts
		want int
	}{
		{"pegawai session cannot create", reqOpts{session: h.tokStaffA, body: `{"email":"x@a.test","password":"sekret123","full_name":"X"}`}, http.StatusForbidden},
		{"penyewa session cannot create", reqOpts{session: h.tokTenantA, body: `{"email":"x@a.test","password":"sekret123","full_name":"X"}`}, http.StatusForbidden},
		{"client token cannot create", reqOpts{client: "tok-dbusr-a", body: `{"email":"x@a.test","password":"sekret123","full_name":"X"}`}, http.StatusForbidden},
		{"anonymous cannot create", reqOpts{body: `{"email":"x@a.test","password":"sekret123","full_name":"X"}`}, http.StatusUnauthorized},
		{"role=pegawai rejected here", reqOpts{session: h.tokOwnerA, body: `{"email":"x@a.test","password":"sekret123","full_name":"X","role":"pegawai"}`}, http.StatusBadRequest},
		{"role=owner rejected here", reqOpts{session: h.tokOwnerA, body: `{"email":"x@a.test","password":"sekret123","full_name":"X","role":"owner"}`}, http.StatusBadRequest},
		{"short password", reqOpts{session: h.tokOwnerA, body: `{"email":"x@a.test","password":"short","full_name":"X"}`}, http.StatusBadRequest},
		{"invalid email", reqOpts{session: h.tokOwnerA, body: `{"email":"nope","password":"sekret123","full_name":"X"}`}, http.StatusBadRequest},
		{"missing full_name", reqOpts{session: h.tokOwnerA, body: `{"email":"x@a.test","password":"sekret123"}`}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		code, _, raw := doReq(t, h.router, "POST", "/users", tc.opts)
		if code != tc.want {
			t.Errorf("%s: status=%d want %d body=%s", tc.name, code, tc.want, raw)
		}
	}
}

func TestUsers_ListAndIsolation(t *testing.T) {
	h := setup(t)
	// Owner A sees tenant A's three seeded accounts.
	code, m, raw := doReq(t, h.router, "GET", "/users", reqOpts{session: h.tokOwnerA})
	if code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", code, raw)
	}
	if m["total"] != float64(3) {
		t.Fatalf("total=%v want 3 (%s)", m["total"], raw)
	}
	// Pegawai session may list (ops need the directory) ...
	code, _, _ = doReq(t, h.router, "GET", "/users", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK {
		t.Fatalf("staff list status=%d want 200", code)
	}
	// ... but penyewa and client-token identities may not enumerate it.
	code, _, _ = doReq(t, h.router, "GET", "/users", reqOpts{session: h.tokTenantA})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa list status=%d want 403", code)
	}
	code, _, _ = doReq(t, h.router, "GET", "/users", reqOpts{client: "tok-dbusr-a"})
	if code != http.StatusForbidden {
		t.Fatalf("client-token list status=%d want 403", code)
	}
	// Role filter.
	code, m, _ = doReq(t, h.router, "GET", "/users?role=penyewa", reqOpts{session: h.tokOwnerA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("role filter code=%d total=%v", code, m["total"])
	}
	// Tenant isolation: B's owner sees only B's account, and the same
	// email can be registered independently in B.
	code, m, _ = doReq(t, h.router, "GET", "/users", reqOpts{session: h.tokOwnerB})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("B list code=%d total=%v want 1", code, m["total"])
	}
	code, _, raw = doReq(t, h.router, "POST", "/users", reqOpts{
		session: h.tokOwnerB,
		body:    `{"email":"tenant@a.test","password":"sekret123","full_name":"B Tenant"}`,
	})
	if code != http.StatusCreated {
		t.Fatalf("B create same email status=%d body=%s want 201", code, raw)
	}
}

func TestUsers_PatchGuards(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	var penyewaID, ownerID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email='tenant@a.test'`,
		testutil.Table(h.schemaA, "dblessing_users"))).Scan(&penyewaID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email='owner@a.test'`,
		testutil.Table(h.schemaA, "dblessing_users"))).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}

	// Owner deactivates a penyewa: works, audited.
	code, m, raw := doReq(t, h.router, "PATCH", "/users/"+penyewaID, reqOpts{
		session: h.tokOwnerA, body: `{"is_active":false}`,
	})
	if code != http.StatusOK || m["is_active"] != false {
		t.Fatalf("deactivate code=%d body=%s", code, raw)
	}
	var n int
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE action='user.update'`,
		testutil.Table(h.schemaA, "dblessing_audit_log"))).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("audit update rows=%d want 1", n)
	}

	// Self-deactivation is refused.
	code, _, raw = doReq(t, h.router, "PATCH", "/users/"+ownerID, reqOpts{
		session: h.tokOwnerA, body: `{"is_active":false}`,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("self-deactivate code=%d body=%s want 400", code, raw)
	}
	// Role changes are refused outright.
	code, _, raw = doReq(t, h.router, "PATCH", "/users/"+penyewaID, reqOpts{
		session: h.tokOwnerA, body: `{"role":"pegawai"}`,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("role patch code=%d body=%s want 400", code, raw)
	}
	// Pegawai cannot patch anyone.
	code, _, _ = doReq(t, h.router, "PATCH", "/users/"+penyewaID, reqOpts{
		session: h.tokStaffA, body: `{"full_name":"Hacked"}`,
	})
	if code != http.StatusForbidden {
		t.Fatalf("staff patch code=%d want 403", code)
	}
	// Unknown id -> 404.
	code, _, _ = doReq(t, h.router, "PATCH", "/users/00000000-0000-0000-0000-000000000000", reqOpts{
		session: h.tokOwnerA, body: `{"full_name":"Ghost"}`,
	})
	if code != http.StatusNotFound {
		t.Fatalf("ghost patch code=%d want 404", code)
	}
	// Cross-tenant patch: B's owner patching A's user id -> 404 (RLS).
	code, _, _ = doReq(t, h.router, "PATCH", "/users/"+penyewaID, reqOpts{
		session: h.tokOwnerB, body: `{"full_name":"Cross"}`,
	})
	if code != http.StatusNotFound {
		t.Fatalf("cross-tenant patch code=%d want 404", code)
	}
}
