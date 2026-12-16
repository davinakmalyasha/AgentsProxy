// Mandatory isolation + authorization tests for the users feature.
// The runtime pool connects as the non-superuser app_runtime role so
// RLS applies — this is how production runs and the only way to catch
// cross-tenant leaks. A custom feature without a passing isolation
// test does not ship.
package leads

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
	tenantA = "dblead-a"
	tenantB = "dblead-b"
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
	seedClient(t, ctx, adminPool, schemaA, tenantA, "tok-dblead-a")
	seedClient(t, ctx, adminPool, schemaB, tenantB, "tok-dblead-b")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	tokOwnerA := "sess-lead-a-owner-" + suffix
	tokStaffA := "sess-lead-a-staff-" + suffix
	tokTenantA := "sess-lead-a-tenant-" + suffix
	tokOwnerB := "sess-lead-b-owner-" + suffix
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

func seedLeadType(t *testing.T, h *harness, schema, tenant string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, base_price_idr) VALUES ($1,'Tipe A',1500000) RETURNING id::text`,
		testutil.Table(schema, "dblessing_room_types")), tenant).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestLeads_CreateDedupeAndValidation(t *testing.T) {
	h := setup(t)
	typeID := seedLeadType(t, h, h.schemaA, tenantA)
	body := fmt.Sprintf(`{"name":"Budi","whatsapp":"+62 815-1416-0399","room_type_id":%q,"floor_pref":2,"dedupe_key":"submit-1","source":"landing"}`, typeID)

	code, m, raw := doReq(t, h.router, "POST", "/leads/", reqOpts{client: "tok-dblead-a", body: body})
	if code != http.StatusCreated {
		t.Fatalf("create code=%d body=%s", code, raw)
	}
	if m["whatsapp"] != "+6281514160399" || m["status"] != "new" {
		t.Fatalf("created=%v", m)
	}
	id := m["id"]
	// Retry with same dedupe key (double submit) dedupes to same lead.
	code, m2, raw := doReq(t, h.router, "POST", "/leads/", reqOpts{client: "tok-dblead-a", body: body})
	if code != http.StatusOK || m2["id"] != id {
		t.Fatalf("dedupe code=%d body=%s want 200 same id %v", code, raw, id)
	}
	// Validation.
	code, _, _ = doReq(t, h.router, "POST", "/leads/", reqOpts{client: "tok-dblead-a",
		body: `{"name":"X","whatsapp":"abc"}`})
	if code != http.StatusBadRequest {
		t.Fatalf("bad whatsapp code=%d want 400", code)
	}
	code, _, _ = doReq(t, h.router, "POST", "/leads/", reqOpts{client: "tok-dblead-a",
		body: `{"name":"X","whatsapp":"081514160399","room_type_id":"00000000-0000-0000-0000-000000000999"}`})
	if code != http.StatusBadRequest {
		t.Fatalf("unknown type code=%d want 400", code)
	}
	code, _, _ = doReq(t, h.router, "POST", "/leads/", reqOpts{client: "tok-dblead-a",
		body: `{"name":"X","whatsapp":"081514160399","extra_field":1}`})
	if code != http.StatusBadRequest {
		t.Fatalf("unknown field code=%d want 400 (strict decode)", code)
	}
	// Anonymous (no identity) cannot create.
	code, _, _ = doReq(t, h.router, "POST", "/leads/", reqOpts{
		body: `{"name":"Anon","whatsapp":"081514160399"}`})
	if code != http.StatusUnauthorized {
		t.Fatalf("anon create code=%d want 401", code)
	}
	// A logged-in penyewa cannot inject rows into the lead pipeline;
	// staff sessions still can (the landing route uses the client token).
	code, _, raw = doReq(t, h.router, "POST", "/leads/", reqOpts{session: h.tokTenantA,
		body: `{"name":"Penyewa","whatsapp":"081514160399"}`})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa create code=%d want 403 body=%s", code, raw)
	}
	code, _, raw = doReq(t, h.router, "POST", "/leads/", reqOpts{session: h.tokStaffA,
		body: `{"name":"Staf","whatsapp":"081514160399"}`})
	if code != http.StatusCreated {
		t.Fatalf("staff create code=%d body=%s", code, raw)
	}
}

func TestLeads_StaffPipelineAndIsolation(t *testing.T) {
	h := setup(t)
	typeID := seedLeadType(t, h, h.schemaA, tenantA)
	_ = typeID
	code, m, raw := doReq(t, h.router, "POST", "/leads/", reqOpts{client: "tok-dblead-a",
		body: `{"name":"Sari","whatsapp":"0812000111"}`})
	if code != http.StatusCreated {
		t.Fatalf("seed lead code=%d body=%s", code, raw)
	}
	leadID, _ := m["id"].(string)

	// Client token cannot read the pipeline (PII).
	code, _, _ = doReq(t, h.router, "GET", "/leads/", reqOpts{client: "tok-dblead-a"})
	if code != http.StatusForbidden {
		t.Fatalf("client list code=%d want 403", code)
	}
	// Penyewa session cannot read either.
	code, _, _ = doReq(t, h.router, "GET", "/leads/", reqOpts{session: h.tokTenantA})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa list code=%d want 403", code)
	}
	// Staff can list + filter.
	code, m, raw = doReq(t, h.router, "GET", "/leads/?status=new", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("staff list code=%d body=%s", code, raw)
	}
	// Patch: mark contacted (pegawai may work the pipeline).
	code, m, raw = doReq(t, h.router, "PATCH", "/leads/"+leadID, reqOpts{session: h.tokStaffA,
		body: `{"status":"contacted"}`})
	if code != http.StatusOK || m["status"] != "contacted" {
		t.Fatalf("patch contacted code=%d body=%s", code, raw)
	}
	// Conversion must target a penyewa, not staff.
	ctx := context.Background()
	var staffID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email='staff@a.test'`,
		testutil.Table(h.schemaA, "dblessing_users"))).Scan(&staffID); err != nil {
		t.Fatal(err)
	}
	code, _, _ = doReq(t, h.router, "PATCH", "/leads/"+leadID, reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"converted_user_id":%q}`, staffID)})
	if code != http.StatusBadRequest {
		t.Fatalf("convert to staff code=%d want 400", code)
	}
	var tenantUserID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email='tenant@a.test'`,
		testutil.Table(h.schemaA, "dblessing_users"))).Scan(&tenantUserID); err != nil {
		t.Fatal(err)
	}
	code, m, raw = doReq(t, h.router, "PATCH", "/leads/"+leadID, reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"converted_user_id":%q}`, tenantUserID)})
	if code != http.StatusOK || m["status"] != "converted" {
		t.Fatalf("convert code=%d body=%s", code, raw)
	}
	// Isolation: B staff sees none of A's leads, PATCH cross-tenant 404.
	code, m, _ = doReq(t, h.router, "GET", "/leads/", reqOpts{session: h.tokOwnerB})
	if code != http.StatusOK || m["total"] != float64(0) {
		t.Fatalf("B list code=%d total=%v want 0", code, m["total"])
	}
	code, _, _ = doReq(t, h.router, "PATCH", "/leads/"+leadID, reqOpts{session: h.tokOwnerB,
		body: `{"status":"lost"}`})
	if code != http.StatusNotFound {
		t.Fatalf("cross-tenant patch code=%d want 404", code)
	}
}

// The dashboard conversion form submits the status select together
// with converted_user_id. The UPDATE must not assign status twice
// (PostgreSQL rejects duplicate SET targets) and conversion still wins.
func TestLeads_ConvertAcceptsStatusFieldToo(t *testing.T) {
	h := setup(t)
	createLead := func(name string) string {
		t.Helper()
		code, m, raw := doReq(t, h.router, "POST", "/leads/", reqOpts{client: "tok-dblead-a",
			body: fmt.Sprintf(`{"name":%q,"whatsapp":"0812000222"}`, name)})
		if code != http.StatusCreated {
			t.Fatalf("seed lead code=%d body=%s", code, raw)
		}
		return m["id"].(string)
	}
	ctx := context.Background()
	var tenantUserID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email='tenant@a.test'`,
		testutil.Table(h.schemaA, "dblessing_users"))).Scan(&tenantUserID); err != nil {
		t.Fatal(err)
	}

	// status=converted + converted_user_id together (the form's exact shape).
	leadID := createLead("Dewi")
	code, m, raw := doReq(t, h.router, "PATCH", "/leads/"+leadID, reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"status":"converted","converted_user_id":%q}`, tenantUserID)})
	if code != http.StatusOK || m["status"] != "converted" || m["converted_user_id"] != tenantUserID {
		t.Fatalf("convert with status code=%d body=%s", code, raw)
	}

	// A conflicting status in the same request still ends converted.
	leadID2 := createLead("Eka")
	code, m, raw = doReq(t, h.router, "PATCH", "/leads/"+leadID2, reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"status":"contacted","converted_user_id":%q}`, tenantUserID)})
	if code != http.StatusOK || m["status"] != "converted" || m["converted_user_id"] != tenantUserID {
		t.Fatalf("convert overrides status code=%d body=%s", code, raw)
	}
}

func TestLeads_GetByPenyewaAndClientForbidden(t *testing.T) {
	h := setup(t)
	code, m, raw := doReq(t, h.router, "POST", "/leads/", reqOpts{client: "tok-dblead-a",
		body: `{"name":"Sari","whatsapp":"0812000111"}`})
	if code != http.StatusCreated {
		t.Fatalf("seed lead code=%d body=%s", code, raw)
	}
	leadID, _ := m["id"].(string)

	for _, tc := range []struct {
		name string
		o    reqOpts
	}{
		{"penyewa", reqOpts{session: h.tokTenantA}},
		{"client", reqOpts{client: "tok-dblead-a"}},
	} {
		code, m, raw := doReq(t, h.router, "GET", "/leads/"+leadID, tc.o)
		if code != http.StatusForbidden {
			t.Fatalf("%s get lead code=%d body=%s want 403", tc.name, code, raw)
		}
		if c, _ := m["code"].(string); c == "" {
			t.Fatalf("%s get lead missing error code body=%s", tc.name, raw)
		}
	}
}
