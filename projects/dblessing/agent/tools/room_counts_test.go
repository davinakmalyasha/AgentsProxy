package dblessingkost

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/db"
	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

// Roles matrix: the occupancy tool is staff-only. Anon (public widget,
// caller-supplied tenant) and penyewa (tenant sessions) must never
// receive it — including via the platform fallback defaults.
func TestAgentToolRolesMatrix(t *testing.T) {
	// tool -> roles that must / must not receive it. Owner always
	// receives every tool (platform rule).
	matrix := map[string]map[string]bool{
		"get_room_counts":           {"pegawai": true, "client": false, "anon": false, "penyewa": false, "public": false},
		"get_room_pricing":          {"pegawai": true, "client": true, "anon": true, "penyewa": true, "public": false},
		"get_vacant_rooms":          {"pegawai": true, "client": true, "anon": true, "penyewa": true, "public": false},
		"list_tenants_due":          {"pegawai": true, "client": false, "anon": false, "penyewa": false, "public": false},
		"get_invoice":               {"pegawai": true, "client": false, "anon": false, "penyewa": false, "public": false},
		"record_rent_payment":       {"pegawai": true, "client": false, "anon": false, "penyewa": false, "public": false},
		"list_open_complaints":      {"pegawai": true, "client": false, "anon": false, "penyewa": false, "public": false},
		"reply_complaint":           {"pegawai": true, "client": false, "anon": false, "penyewa": false, "public": false},
		"generate_monthly_invoices": {"pegawai": false, "client": false, "anon": false, "penyewa": false, "public": false},
		"confirm_payment_claim":     {"pegawai": true, "client": false, "anon": false, "penyewa": false, "public": false},
		"set_reminder":              {"pegawai": false, "client": false, "anon": false, "penyewa": false, "public": false},
		"get_ticket":                {"pegawai": true, "client": false, "anon": false, "penyewa": false, "public": false},
		"list_pending_claims":       {"pegawai": true, "client": false, "anon": false, "penyewa": false, "public": false},
		"decline_payment_claim":     {"pegawai": true, "client": false, "anon": false, "penyewa": false, "public": false},
		"run_reminders":             {"pegawai": false, "client": false, "anon": false, "penyewa": false, "public": false},
		"get_invoice_pdf_link":      {"pegawai": true, "client": false, "anon": false, "penyewa": false, "public": false},
	}
	for tool, roles := range matrix {
		for role, want := range roles {
			ts := agentstools.NewToolSetFor(nil, "dblessing", role)
			found := false
			for _, n := range ts.Names() {
				if n == tool {
					found = true
				}
			}
			if found != want {
				t.Errorf("tool %s role %s: present=%v want %v", tool, role, found, want)
			}
		}
		// Owner sees everything.
		ts := agentstools.NewToolSetFor(nil, "dblessing", "owner")
		found := false
		for _, n := range ts.Names() {
			if n == tool {
				found = true
			}
		}
		if !found {
			t.Errorf("tool %s role owner: present=false want true", tool)
		}
	}

	// The matrix must cover every dblessing-registered tool both ways:
	// a newly registered tool can't silently skip the role assertions,
	// and a removed tool can't linger as a phantom matrix entry.
	// Platform-global tools (empty tenant, e.g. tenant_info) are
	// appended to every tenant and are not part of this project matrix.
	projectNames := map[string]bool{}
	for _, t := range agentstools.AllTools(nil) {
		if t.Tenant == "dblessing" {
			projectNames[t.Name] = true
		}
	}
	ownerNames := map[string]bool{}
	for _, n := range agentstools.NewToolSetFor(nil, "dblessing", "owner").Names() {
		ownerNames[n] = true
	}
	for name := range projectNames {
		if _, ok := matrix[name]; !ok {
			t.Errorf("tool %s is registered but missing from the role matrix", name)
		}
		if !ownerNames[name] {
			t.Errorf("tool %s registered for dblessing but not offered to owner", name)
		}
	}
	for name := range matrix {
		if !projectNames[name] {
			t.Errorf("role matrix lists %s which is not registered for dblessing", name)
		}
	}
}

func setupToolDB(t *testing.T) (tool agentstools.Tool, admin *pgxpool.Pool, schema, tenant string, pool *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping tool DB test")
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

	tenant = "dbltool"
	if _, err := adminPool.Exec(ctx, `DELETE FROM clients WHERE tenant_id=$1`, tenant); err != nil {
		t.Fatal(err)
	}
	schema = testutil.CloneTenantSchema(t, ctx, adminPool, tenant)
	if _, err := adminPool.Exec(ctx,
		`INSERT INTO clients (name, tenant_id, token_hash, monthly_quota_tokens, status, vertical, features, db_schema)
		 VALUES ('tool test', $1, $2, 1000, 'active', 'property', ARRAY['records','users','settings'], $3)`,
		tenant, auth.HashToken("tok-dbltool"), schema); err != nil {
		t.Fatal(err)
	}
	runtimePool := testutil.RuntimePool(t, ctx, dsn)
	return getRoomCountsTool(runtimePool), adminPool, schema, tenant, runtimePool
}

func seedRoom(t *testing.T, admin *pgxpool.Pool, schema, tenant string, floor int, number, status string) {
	t.Helper()
	ctx := context.Background()
	var typeID string
	err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, base_price_idr) VALUES ($1,'Tipe A',1500000)
		 ON CONFLICT DO NOTHING RETURNING id::text`, testutil.Table(schema, "dblessing_room_types")), tenant).Scan(&typeID)
	if err != nil {
		// Type may already exist from a prior seed in this clone.
		if qerr := admin.QueryRow(ctx, fmt.Sprintf(
			`SELECT id::text FROM %s WHERE tenant_id=$1 ORDER BY created_at LIMIT 1`,
			testutil.Table(schema, "dblessing_room_types")), tenant).Scan(&typeID); qerr != nil {
			t.Fatal(qerr)
		}
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, room_type_id, floor, room_number, status)
		 VALUES ($1,$2,$3,$4,$5)`, testutil.Table(schema, "dblessing_rooms")),
		tenant, typeID, floor, number, status); err != nil {
		t.Fatal(err)
	}
}

func TestGetRoomCounts_DB(t *testing.T) {
	tool, admin, schema, tenant, _ := setupToolDB(t)
	ctx := context.Background()

	// Empty building: honest empty answer, not an error.
	out := tool.Run(ctx, tenant, json.RawMessage(`{}`))
	if out != "tidak ada kamar terdaftar" {
		t.Fatalf("empty out=%q", out)
	}

	seedRoom(t, admin, schema, tenant, 1, "101", "vacant")
	seedRoom(t, admin, schema, tenant, 1, "102", "occupied")
	seedRoom(t, admin, schema, tenant, 2, "201", "vacant")

	out = tool.Run(ctx, tenant, json.RawMessage(`{}`))
	want := "Lt.1 occupied: 1; Lt.1 vacant: 1; Lt.2 vacant: 1"
	if out != want {
		t.Fatalf("all floors out=%q want %q", out, want)
	}

	out = tool.Run(ctx, tenant, json.RawMessage(`{"floor":2}`))
	if out != "Lt.2 vacant: 1" {
		t.Fatalf("floor filter out=%q", out)
	}

	// Invalid inputs produce generic errors, never raw internals.
	out = tool.Run(ctx, tenant, json.RawMessage(`{"floor":0}`))
	if out != "error: floor must be >= 1" {
		t.Fatalf("floor 0 out=%q", out)
	}
	out = tool.Run(ctx, tenant, json.RawMessage(`{"floor":"x"}`))
	if out != "error: invalid arguments" {
		t.Fatalf("bad json out=%q", out)
	}
	// Cross-tenant: an unknown tenant id fails the tenant-scoped
	// transaction and surfaces the generic error — never another
	// tenant's room counts.
	out = tool.Run(ctx, "dbltool-other", json.RawMessage(`{}`))
	if out != "error: gagal mengambil data kamar" {
		t.Fatalf("cross-tenant out=%q want generic error", out)
	}
}
