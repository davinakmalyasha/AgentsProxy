package db

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestClientsUsageRLSEnabled pins migration 063: clients and usage must
// have row security ENABLED by the migration chain itself. 033 shipped
// only the policies (production had RLS enabled out-of-band), so a
// fresh database used to come up with these tables unprotected behind
// the permissive policies.
//
// Also proves the runtime still appends usage and can resolve clients
// through the narrow registry definer after migration 102 revoked direct
// SELECT on the table.
func TestClientsUsageRLSEnabled(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	adminDSN := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	if adminDSN == "" {
		adminDSN = dsn
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	adminPool, err := NewPool(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer adminPool.Close()
	if err := Migrate(ctx, adminPool); err != nil {
		t.Fatal(err)
	}

	// RLS enabled, not forced (owner writes must keep working).
	for _, table := range []string{"clients", "usage"} {
		var rls, force bool
		if err := adminPool.QueryRow(ctx,
			`SELECT relrowsecurity, relforcerowsecurity
			   FROM pg_class
			  WHERE relname = $1 AND relnamespace = 'public'::regnamespace`, table).
			Scan(&rls, &force); err != nil {
			t.Fatal(err)
		}
		if !rls {
			t.Errorf("%s: relrowsecurity = false, want true (migration 063)", table)
		}
		if force {
			t.Errorf("%s: relforcerowsecurity = true, want false (owner provisioning depends on it)", table)
		}
	}

	// The policies the runtime depends on are present.
	want := map[string][]string{
		// clients reads go through private.tenant_lookup after 102, so the
		// blanket app_runtime policy must be absent.
		"clients": {"clients_registry_reader", "clients_platform_admin"},
		// Reads go through private.month_tokens; 084 removes the blanket
		// read policy that 063 accidentally restored.
		"usage": {"usage_write_runtime", "usage_platform_admin"},
	}
	rows, err := adminPool.Query(ctx,
		`SELECT tablename, policyname FROM pg_policies WHERE tablename IN ('clients','usage')`)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]map[string]bool{}
	for rows.Next() {
		var table, policy string
		if err := rows.Scan(&table, &policy); err != nil {
			t.Fatal(err)
		}
		if have[table] == nil {
			have[table] = map[string]bool{}
		}
		have[table][policy] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for table, policies := range want {
		for _, p := range policies {
			if !have[table][p] {
				t.Errorf("missing policy %s on %s", p, table)
			}
		}
	}
	if have["clients"]["clients_read_runtime"] {
		t.Error("clients_read_runtime must be absent; direct registry reads belong to private.client_by_token/tenant_lookup")
	}
	if have["usage"]["usage_read_runtime"] {
		t.Error("usage_read_runtime must be absent; all-tenant usage reads belong to private.month_tokens")
	}

	// Behavior: app_runtime cannot read clients directly; the registry
	// definer resolves the seeded row (cleanup stays on the admin pool).
	const tenant = "rls63-test"
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cpool, err := NewPool(cctx, adminDSN)
		if err != nil {
			return
		}
		defer cpool.Close()
		cpool.Exec(cctx, `DELETE FROM usage WHERE client_id IN (SELECT id FROM clients WHERE tenant_id = $1)`, tenant)
		cpool.Exec(cctx, `DELETE FROM clients WHERE tenant_id = $1`, tenant)
	})
	if _, err := adminPool.Exec(ctx,
		`INSERT INTO clients (name, tenant_id, token_hash, monthly_quota_tokens, status)
		 VALUES ('rls63', $1, 'rls63-hash', 1000000, 'active')
		 ON CONFLICT (tenant_id) DO NOTHING`, tenant); err != nil {
		t.Fatal(err)
	}

	runtimePool, err := NewPool(ctx, toRuntimeDSN(dsn))
	if err != nil {
		t.Fatal(err)
	}
	defer runtimePool.Close()

	var n int
	if err := runtimePool.QueryRow(ctx,
		`SELECT count(*) FROM clients WHERE tenant_id = $1`, tenant).Scan(&n); err == nil {
		t.Fatal("app_runtime SELECT clients must be denied after migration 102")
	} else if !strings.Contains(err.Error(), "42501") {
		t.Fatalf("app_runtime SELECT clients: expected 42501, got %v", err)
	}
	if err := runtimePool.QueryRow(ctx,
		`SELECT count(*) FROM private.tenant_lookup($1) WHERE tenant_id = $1`, tenant).Scan(&n); err != nil {
		t.Fatalf("app_runtime tenant_lookup under RLS: %v", err)
	}
	if n != 1 {
		t.Errorf("app_runtime tenant_lookup sees %d client rows, want 1", n)
	}
	var clientID string
	if err := adminPool.QueryRow(ctx,
		`SELECT id::text FROM clients WHERE tenant_id = $1`, tenant).Scan(&clientID); err != nil {
		t.Fatal(err)
	}
	tx, err := runtimePool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.client_id', $1, true)`, clientID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO usage (client_id, tokens_in, tokens_out, cost_usd, model, kind)
		 VALUES ($1::uuid, 1, 1, 0, 'test-model', 'chat')`, clientID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("app_runtime INSERT usage under RLS: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// No SELECT policy means RLS filters every row, including the row just
	// inserted. The quota path uses private.month_tokens instead.
	var usageRows int
	if err := runtimePool.QueryRow(ctx, `SELECT count(*) FROM usage`).Scan(&usageRows); err != nil {
		t.Fatalf("app_runtime SELECT usage: %v", err)
	}
	if usageRows != 0 {
		t.Errorf("app_runtime sees %d usage rows; want 0 without usage_read_runtime", usageRows)
	}
}
