package db

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLeastPrivilegeRoleMatrix pins the split from migration 101/102. The
// checks run with SET ROLE on a trusted admin connection so they work with
// local trust auth and with managed test databases that do not expose a
// password-bearing app_runtime DSN.
func TestLeastPrivilegeRoleMatrix(t *testing.T) {
	adminDSN := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if adminDSN == "" {
		adminDSN = os.Getenv("TEST_DATABASE_URL")
	}
	if adminDSN == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin, err := NewPool(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if err := Migrate(ctx, admin); err != nil {
		t.Fatal(err)
	}

	const tenant = "role-matrix"
	cleanup := func() {
		_, _ = admin.Exec(context.Background(),
			`DELETE FROM public.report_jobs WHERE tenant_id = $1`, tenant)
		_, _ = admin.Exec(context.Background(),
			`DELETE FROM public.admin_audit_log WHERE target = $1`, "role-matrix")
		_, _ = admin.Exec(context.Background(),
			`DELETE FROM public.clients WHERE tenant_id = $1`, tenant)
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := admin.Exec(ctx,
		`INSERT INTO clients (name, tenant_id, token_hash, monthly_quota_tokens, status, vertical, features)
		 VALUES ('Role matrix', $1, 'role-matrix-hash', 1000000, 'active', 'sports', ARRAY['records'])
		 ON CONFLICT (tenant_id) DO NOTHING`, tenant); err != nil {
		t.Fatal(err)
	}

	assertAllowed := func(role, sql string, args ...any) {
		t.Helper()
		c, err := admin.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Release()
		if _, err := c.Exec(ctx, "SET ROLE "+role); err != nil {
			t.Fatal(err)
		}
		defer c.Exec(context.Background(), "RESET ROLE")
		if _, err := c.Exec(ctx, sql, args...); err != nil {
			t.Errorf("%s should be allowed for %s: %v", sql, role, err)
		}
	}

	assertDenied := func(role, sql string, args ...any) {
		t.Helper()
		c, err := admin.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Release()
		if _, err := c.Exec(ctx, "SET ROLE "+role); err != nil {
			t.Fatal(err)
		}
		defer c.Exec(context.Background(), "RESET ROLE")
		_, err = c.Exec(ctx, sql, args...)
		if err == nil {
			t.Errorf("%s should be denied for %s", sql, role)
			return
		}
		if !strings.Contains(err.Error(), "42501") {
			t.Errorf("%s denied for %s with unexpected error: %v", sql, role, err)
		}
	}

	// Registry: app_runtime gets lookups, not the table.
	assertDenied("app_runtime", `SELECT id FROM public.clients LIMIT 1`)
	assertAllowed("app_runtime", `SELECT tenant_id FROM private.tenant_lookup($1)`, tenant)
	assertAllowed("app_runtime", `SELECT tenant_id FROM private.client_by_token('role-matrix-hash')`)

	// Platform admin can provision and audit, but not erase history or
	// reach tenant/agency business data.
	assertAllowed("platform_admin", `SELECT id FROM public.clients WHERE tenant_id = $1`, tenant)
	assertAllowed("platform_admin", `UPDATE public.clients SET name = name WHERE tenant_id = $1`, tenant)
	assertDenied("platform_admin", `DELETE FROM public.clients WHERE tenant_id = $1`, tenant)
	assertAllowed("platform_admin",
		`INSERT INTO public.admin_audit_log (actor, action, method, path, target)
		 VALUES ('matrix', 'test', 'POST', '/test', $1)`, "role-matrix")
	assertDenied("platform_admin",
		`DELETE FROM public.admin_audit_log WHERE target = $1`, "role-matrix")
	assertDenied("platform_admin", `SELECT id FROM public.tenant_records LIMIT 1`)
	assertDenied("platform_admin", `SELECT id FROM public.users LIMIT 1`)
	assertAllowed("platform_admin", `SELECT project_slug FROM public.project_migrations LIMIT 1`)
	// The hourly janitor runs the fixed-cutoff definer as platform_admin and
	// must be able to purge the post-101 tables granted in migration 112.
	assertAllowed("platform_admin", `SELECT private.maintenance_tick_v2()`)
	var canPurgeCapabilities, canPurgeQuotaReservations bool
	if err := admin.QueryRow(ctx,
		`SELECT has_table_privilege('maintenance_owner','public.staff_mfa_enrollment_capabilities','DELETE'),
		        has_table_privilege('maintenance_owner','public.quota_reservations','DELETE')`,
	).Scan(&canPurgeCapabilities, &canPurgeQuotaReservations); err != nil {
		t.Fatal(err)
	}
	if !canPurgeCapabilities || !canPurgeQuotaReservations {
		t.Errorf("maintenance_owner lacks DELETE on a post-101 table: capabilities=%v quota=%v",
			canPurgeCapabilities, canPurgeQuotaReservations)
	}

	// Agency runtime owns only the agency plane.
	assertAllowed("agency_runtime", `SELECT id FROM public.users LIMIT 1`)
	assertDenied("agency_runtime", `SELECT id FROM public.clients LIMIT 1`)
	assertDenied("agency_runtime", `SELECT id FROM public.tenant_records LIMIT 1`)

	// CI schema reader sees only the registry and migration ledgers.
	assertAllowed("schema_reader", `SELECT version FROM public.schema_migrations LIMIT 1`)
	assertAllowed("schema_reader", `SELECT project_slug FROM public.project_migrations LIMIT 1`)
	assertAllowed("schema_reader", `SELECT tenant_id FROM private.tenant_registry()`)
	assertDenied("schema_reader", `SELECT id FROM public.clients LIMIT 1`)
	assertDenied("schema_reader", `SELECT id FROM public.users LIMIT 1`)
	assertDenied("schema_reader", `SELECT id FROM public.tenant_records LIMIT 1`)

	// Report worker: enqueue as app_runtime with the tenant GUC, then
	// claim/complete through platform_admin. platform_admin has no direct
	// SELECT on report_jobs, proving the definer is the only path.
	var jobID string
	c, err := admin.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "SET ROLE app_runtime"); err != nil {
		c.Release()
		t.Fatal(err)
	}
	tx, err := c.Begin(ctx)
	if err != nil {
		_, _ = c.Exec(context.Background(), "RESET ROLE")
		c.Release()
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx,
		`SELECT set_config('app.tenant_id', $1, true), set_config('app.client_id', NULL, true)`, tenant); err != nil {
		_ = tx.Rollback(ctx)
		_, _ = c.Exec(context.Background(), "RESET ROLE")
		c.Release()
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx,
		`INSERT INTO report_jobs (tenant_id, from_date, to_date, kind)
		 VALUES ($1, current_date, current_date, 'semua') RETURNING id::text`, tenant).Scan(&jobID); err != nil {
		_ = tx.Rollback(ctx)
		_, _ = c.Exec(context.Background(), "RESET ROLE")
		c.Release()
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		_, _ = c.Exec(context.Background(), "RESET ROLE")
		c.Release()
		t.Fatal(err)
	}
	_, _ = c.Exec(context.Background(), "RESET ROLE")
	c.Release()

	assertDenied("platform_admin", `SELECT id FROM public.report_jobs LIMIT 1`)
	var claimed string
	pc, err := admin.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pc.Exec(ctx, "SET ROLE platform_admin"); err != nil {
		pc.Release()
		t.Fatal(err)
	}
	if err := pc.QueryRow(ctx,
		`SELECT id::text FROM private.report_job_claim()`).Scan(&claimed); err != nil {
		_, _ = pc.Exec(context.Background(), "RESET ROLE")
		pc.Release()
		t.Fatal(err)
	}
	if claimed != jobID {
		t.Errorf("claimed job %q want %q", claimed, jobID)
	}
	if _, err := pc.Exec(ctx,
		`SELECT private.report_job_complete($1::uuid, 'role-matrix/report.xlsx', 'report.xlsx', 1)`, jobID); err != nil {
		_, _ = pc.Exec(context.Background(), "RESET ROLE")
		pc.Release()
		t.Fatal(err)
	}
	_, _ = pc.Exec(context.Background(), "RESET ROLE")
	pc.Release()

	var status string
	if err := admin.QueryRow(ctx, `SELECT status FROM report_jobs WHERE id = $1::uuid`, jobID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "done" {
		t.Errorf("report job status = %q want done", status)
	}
}
