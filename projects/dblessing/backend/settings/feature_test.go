// Mandatory authorization tests for the settings feature. The
// runtime pool connects as app_runtime so RLS applies. The critical
// property: payment instructions (QRIS image, bank text) change only
// on a real owner session — never a client token, never pegawai.
package settings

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
	tenantA = "dbset-a"
	tenantB = "dbset-b"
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
	seedClient(t, ctx, adminPool, schemaA, tenantA, "tok-dbset-a")
	seedClient(t, ctx, adminPool, schemaB, tenantB, "tok-dbset-b")
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	tokOwnerA := "sess-set-a-owner-" + suffix
	tokStaffA := "sess-set-a-staff-" + suffix
	tokTenantA := "sess-set-a-tenant-" + suffix
	tokOwnerB := "sess-set-b-owner-" + suffix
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
	return &harness{router: fr, admin: adminPool, schemaA: schemaA, schemaB: schemaB, tokOwnerA: tokOwnerA, tokStaffA: tokStaffA, tokTenantA: tokTenantA, tokOwnerB: tokOwnerB}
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

func doReq(t *testing.T, h http.Handler, method, path, session, client, body string) (int, map[string]any, string) {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	var rdr io.Reader
	if body != "" {
		rdr = bytes.NewReader([]byte(body))
	}
	req, _ := http.NewRequest(method, srv.URL+path, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if session != "" {
		req.Header.Set("X-Session-Token", session)
	}
	if client != "" {
		req.Header.Set("X-Client-Token", client)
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

func TestSettings_GetDefaultAndOwnerPatch(t *testing.T) {
	h := setup(t)
	// No row yet: GET returns sane defaults, not 404.
	code, m, raw := doReq(t, h.router, "GET", "/settings", h.tokOwnerA, "", "")
	if code != http.StatusOK || m["kos_name"] != "" || m["late_fee_grace_days"] != float64(3) {
		t.Fatalf("default get code=%d body=%s", code, raw)
	}
	// Owner patches payment instructions + identity.
	code, m, raw = doReq(t, h.router, "PATCH", "/settings", h.tokOwnerA, "",
		`{"kos_name":"D'Blessing Kost","whatsapp":"081514160399","qris_image_url":"https://cdn.example/qris.png","bank_instructions":"BCA 123","late_fee_enabled":true,"late_fee_grace_days":5}`)
	if code != http.StatusOK {
		t.Fatalf("patch code=%d body=%s", code, raw)
	}
	if m["kos_name"] != "D'Blessing Kost" || m["qris_image_url"] != "https://cdn.example/qris.png" {
		t.Fatalf("patched=%v", m)
	}
	// Pegawai can read (ops need the instructions) but not write.
	code, m, _ = doReq(t, h.router, "GET", "/settings", h.tokStaffA, "", "")
	if code != http.StatusOK || m["kos_name"] != "D'Blessing Kost" {
		t.Fatalf("staff get code=%d body=%v", code, m)
	}
	code, _, _ = doReq(t, h.router, "PATCH", "/settings", h.tokStaffA, "", `{"qris_image_url":"https://evil.example/qris.png"}`)
	if code != http.StatusForbidden {
		t.Fatalf("staff patch code=%d want 403", code)
	}
	// Audit row exists for the owner patch.
	ctx := context.Background()
	var n int
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE action='settings.update'`,
		testutil.Table(h.schemaA, "dblessing_audit_log"))).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("audit rows=%d want 1", n)
	}
}

func TestSettings_GuardsAndValidation(t *testing.T) {
	h := setup(t)
	cases := []struct {
		name    string
		method  string
		session string
		client  string
		body    string
		want    int
	}{
		{"client token GET forbidden", "GET", "", "tok-dbset-a", "", http.StatusForbidden},
		{"client token PATCH forbidden", "PATCH", "", "tok-dbset-a", `{"kos_name":"X"}`, http.StatusForbidden},
		{"penyewa GET forbidden", "GET", h.tokTenantA, "", "", http.StatusForbidden},
		{"penyewa PATCH forbidden", "PATCH", h.tokTenantA, "", `{"kos_name":"X"}`, http.StatusForbidden},
		{"anonymous GET unauthorized", "GET", "", "", "", http.StatusUnauthorized},
		{"invalid whatsapp", "PATCH", h.tokOwnerA, "", `{"whatsapp":"abc"}`, http.StatusBadRequest},
		{"invalid email", "PATCH", h.tokOwnerA, "", `{"email":"nope"}`, http.StatusBadRequest},
		{"late fee percent >100", "PATCH", h.tokOwnerA, "", `{"late_fee_percent":120}`, http.StatusBadRequest},
		{"negative grace days", "PATCH", h.tokOwnerA, "", `{"late_fee_grace_days":-1}`, http.StatusBadRequest},
		{"gallery not array", "PATCH", h.tokOwnerA, "", `{"gallery_urls":{"a":1}}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		code, _, raw := doReq(t, h.router, tc.method, "/settings", tc.session, tc.client, tc.body)
		if code != tc.want {
			t.Errorf("%s: code=%d want %d body=%s", tc.name, code, tc.want, raw)
		}
	}
}

func TestSettings_TenantIsolation(t *testing.T) {
	h := setup(t)
	code, _, raw := doReq(t, h.router, "PATCH", "/settings", h.tokOwnerA, "", `{"kos_name":"Kos A"}`)
	if code != http.StatusOK {
		t.Fatalf("A patch code=%d body=%s", code, raw)
	}
	code, m, raw := doReq(t, h.router, "GET", "/settings", h.tokOwnerB, "", "")
	if code != http.StatusOK || m["kos_name"] != "" {
		t.Fatalf("B read A's settings: code=%d body=%s", code, raw)
	}
}

func TestSettings_PegawaiCosmeticTierAndAuditContent(t *testing.T) {
	h := setup(t)
	// Pegawai may patch cosmetic fields...
	code, m, raw := doReq(t, h.router, "PATCH", "/settings", h.tokStaffA, "", `{"kos_name":"Kos Baru"}`)
	if code != http.StatusOK || m["kos_name"] != "Kos Baru" {
		t.Fatalf("staff cosmetic patch code=%d body=%s", code, raw)
	}
	// ...but never payment instructions or fee policy (403, and the
	// stored QRIS must be untouched).
	code, _, _ = doReq(t, h.router, "PATCH", "/settings", h.tokStaffA, "", `{"bank_instructions":"BCA 999 a.n. evil"}`)
	if code != http.StatusForbidden {
		t.Fatalf("staff bank patch code=%d want 403", code)
	}
	code, _, _ = doReq(t, h.router, "PATCH", "/settings", h.tokStaffA, "", `{"late_fee_amount_idr":50000}`)
	if code != http.StatusForbidden {
		t.Fatalf("staff late-fee patch code=%d want 403", code)
	}
	// Owner QRIS change: audit row must carry real before/after.
	code, m, raw = doReq(t, h.router, "PATCH", "/settings", h.tokOwnerA, "", `{"qris_image_url":"https://cdn.example/qris-a.png"}`)
	if code != http.StatusOK {
		t.Fatalf("owner qris patch code=%d body=%s", code, raw)
	}
	ctx := context.Background()
	var beforeRaw, afterRaw []byte
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT before_data, after_data FROM %s WHERE action='settings.update' ORDER BY created_at DESC LIMIT 1`,
		testutil.Table(h.schemaA, "dblessing_audit_log"))).Scan(&beforeRaw, &afterRaw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(afterRaw), "qris-a.png") {
		t.Fatalf("audit after_data missing new QRIS: %s", afterRaw)
	}
	var beforeMap map[string]any
	if err := json.Unmarshal(beforeRaw, &beforeMap); err != nil {
		t.Fatal(err)
	}
	if beforeMap["kos_name"] != "Kos Baru" {
		t.Fatalf("audit before_data kos_name=%v want Kos Baru (full before-state)", beforeMap["kos_name"])
	}
}

func TestSettings_StepUpAndStrictDecoding(t *testing.T) {
	h := setup(t)
	// Empty patch -> 400 (no fields).
	code, _, raw := doReq(t, h.router, "PATCH", "/settings", h.tokOwnerA, "", `{}`)
	if code != http.StatusBadRequest {
		t.Fatalf("empty patch code=%d want 400 body=%s", code, raw)
	}
	// Typo'd unknown field -> 400 (strict decode), not silent 200.
	code, _, _ = doReq(t, h.router, "PATCH", "/settings", h.tokOwnerA, "", `{"kos_nme":"Typo"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("typo field code=%d want 400", code)
	}
	// Backdate the owner session past the recent-auth window: even a
	// cosmetic owner patch now requires re-authentication.
	ctx := context.Background()
	if _, err := h.admin.Exec(ctx,
		`UPDATE public.staff_sessions SET created_at = now() - interval '1 hour'
		  WHERE token_hash = $1`, auth.HashToken(h.tokOwnerA)); err != nil {
		t.Fatal(err)
	}
	code, _, raw = doReq(t, h.router, "PATCH", "/settings", h.tokOwnerA, "", `{"kos_name":"Stale"}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("stale owner patch code=%d want 401 body=%s", code, raw)
	}
	// Non-https image URL schemes are refused.
	code, _, _ = doReq(t, h.router, "PATCH", "/settings", h.tokStaffA, "", `{"hero_image_url":"javascript:alert(1)"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("javascript URL code=%d want 400", code)
	}
}
