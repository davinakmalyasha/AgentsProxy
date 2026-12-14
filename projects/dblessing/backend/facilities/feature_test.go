// Mandatory isolation + authorization tests for the users feature.
// The runtime pool connects as the non-superuser app_runtime role so
// RLS applies — this is how production runs and the only way to catch
// cross-tenant leaks. A custom feature without a passing isolation
// test does not ship.
package facilities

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
	tenantA = "dbfac-a"
	tenantB = "dbfac-b"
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
	seedClient(t, ctx, adminPool, schemaA, tenantA, "tok-dbfac-a")
	seedClient(t, ctx, adminPool, schemaB, tenantB, "tok-dbfac-b")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	tokOwnerA := "sess-fac-a-owner-" + suffix
	tokStaffA := "sess-fac-a-staff-" + suffix
	tokTenantA := "sess-fac-a-tenant-" + suffix
	tokOwnerB := "sess-fac-b-owner-" + suffix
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

func seedSettingsWithSecrets(t *testing.T, h *harness, schema, tenant string) {
	t.Helper()
	ctx := context.Background()
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, kos_name, whatsapp, qris_image_url, bank_instructions,
		                late_fee_amount_idr, facilities_public)
		 VALUES ($1,'D''Blessing Kost','081514160399','https://secret.example/qris.png','BCA 123456 a.n. SECRET',75000,'["WiFi"]'::jsonb)
		 ON CONFLICT (tenant_id) DO NOTHING`,
		testutil.Table(schema, "dblessing_settings")), tenant); err != nil {
		t.Fatal(err)
	}
}

func TestFacilities_PublicProjectionExcludesPaymentFields(t *testing.T) {
	h := setup(t)
	seedSettingsWithSecrets(t, h, h.schemaA, tenantA)

	code, m, raw := doReq(t, h.router, "GET", "/facilities/", reqOpts{client: "tok-dbfac-a"})
	if code != http.StatusOK {
		t.Fatalf("facilities code=%d body=%s", code, raw)
	}
	if m["kos_name"] != "D'Blessing Kost" || m["whatsapp"] != "081514160399" {
		t.Fatalf("projection=%v", m)
	}
	// Payment-routing and policy fields must NEVER appear, by key or value.
	for _, leak := range []string{"qris", "SECRET", "bank_instructions", "late_fee", "123456"} {
		if strings.Contains(raw, leak) {
			t.Fatalf("facilities response leaks %q: %s", leak, raw)
		}
	}
	// Tenant isolation: B has no settings row -> defaults only.
	code, m, raw = doReq(t, h.router, "GET", "/facilities/", reqOpts{client: "tok-dbfac-b"})
	if code != http.StatusOK || m["kos_name"] != "D'Blessing Kost" || m["whatsapp"] != "" {
		t.Fatalf("B facilities code=%d body=%s", code, raw)
	}
}

func TestFacilities_NoSettingsRowReturnsDefaults(t *testing.T) {
	h := setup(t)
	code, m, raw := doReq(t, h.router, "GET", "/facilities/", reqOpts{session: h.tokOwnerA})
	if code != http.StatusOK || m["kos_name"] != "D'Blessing Kost" {
		t.Fatalf("defaults code=%d body=%s", code, raw)
	}
}
