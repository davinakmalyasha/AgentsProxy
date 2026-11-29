package db

import (
	"context"
	"testing"
	"time"
)

// TestQuotaReservationContract pins the durable ledger shape and least-privilege
// boundary. Runtime code gets scoped RPCs only; it cannot read or mutate the
// reservation table directly, and a complete lifecycle works as app_runtime.
func TestQuotaReservationContract(t *testing.T) {
	dsn := migrateDSN()
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping quota reservation contract test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	pool, err := NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	var tableOK, rls, activeIndex, runtimeSelect, runtimeInsert, runtimeUpdate bool
	var reserveExec, releaseExec, commitExec, aggregateExec, lockExec, legacyExec bool
	if err := pool.QueryRow(ctx, `
		SELECT
		  to_regclass('public.quota_reservations') IS NOT NULL,
		  COALESCE((SELECT relrowsecurity AND relforcerowsecurity FROM pg_class
		             WHERE oid = 'public.quota_reservations'::regclass), false),
		  to_regclass('public.quota_reservations_active_month_idx') IS NOT NULL,
		  has_table_privilege('app_runtime', 'public.quota_reservations', 'SELECT'),
		  has_table_privilege('app_runtime', 'public.quota_reservations', 'INSERT'),
		  has_table_privilege('app_runtime', 'public.quota_reservations', 'UPDATE'),
		  has_function_privilege('app_runtime', 'private.reserve_quota(uuid,uuid,date,integer,bigint)', 'EXECUTE'),
		  has_function_privilege('app_runtime', 'private.release_quota(uuid,uuid,date)', 'EXECUTE'),
		  has_function_privilege('app_runtime', 'private.commit_quota(uuid,uuid,date,integer,integer,double precision,text,text)', 'EXECUTE'),
		  has_function_privilege('app_runtime', 'private.quota_month_usage(uuid,date)', 'EXECUTE'),
		  has_function_privilege('app_runtime', 'private.quota_reservation_lock(uuid,date)', 'EXECUTE'),
		  has_function_privilege('app_runtime', 'private.record_usage(uuid,integer,integer,double precision,text,text)', 'EXECUTE')
	`).Scan(&tableOK, &rls, &activeIndex, &runtimeSelect, &runtimeInsert, &runtimeUpdate,
		&reserveExec, &releaseExec, &commitExec, &aggregateExec, &lockExec, &legacyExec); err != nil {
		t.Fatal(err)
	}
	if !tableOK || !rls || !activeIndex || runtimeSelect || runtimeInsert || runtimeUpdate {
		t.Fatalf("ledger shape/grants table=%v rls=%v activeIndex=%v runtimeSelect=%v runtimeInsert=%v runtimeUpdate=%v",
			tableOK, rls, activeIndex, runtimeSelect, runtimeInsert, runtimeUpdate)
	}
	if !reserveExec || !releaseExec || !commitExec || !aggregateExec || lockExec || !legacyExec {
		t.Fatalf("RPC grants reserve=%v release=%v commit=%v aggregate=%v lock=%v legacy=%v",
			reserveExec, releaseExec, commitExec, aggregateExec, lockExec, legacyExec)
	}

	const tenant = "quota-reservation-contract"
	if _, err := pool.Exec(ctx, `DELETE FROM public.clients WHERE tenant_id=$1`, tenant); err != nil {
		t.Fatal(err)
	}
	var clientID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO public.clients (name, tenant_id, token_hash, monthly_quota_tokens, status)
		VALUES ('quota contract', $1, $1, 1000, 'active') RETURNING id::text`, tenant).Scan(&clientID); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(context.Background(), `DELETE FROM public.clients WHERE tenant_id=$1`, tenant)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE app_runtime`); err != nil {
		t.Fatal(err)
	}
	const requestID = "00000000-0000-0000-0000-000000000001"
	var outcome string
	var used int64
	if err := tx.QueryRow(ctx, `
		SELECT outcome, used FROM private.reserve_quota($1::uuid, $2::uuid,
		  date_trunc('month', (now() AT TIME ZONE 'UTC'))::date, 1000, 400)`, requestID, clientID).Scan(&outcome, &used); err != nil {
		t.Fatalf("reserve as app_runtime: %v", err)
	}
	if outcome != "reserved" || used != 400 {
		t.Fatalf("reserve outcome=%s used=%d", outcome, used)
	}
	if err := tx.QueryRow(ctx, `
		SELECT outcome, used FROM private.commit_quota($1::uuid, $2::uuid,
		  date_trunc('month', (now() AT TIME ZONE 'UTC'))::date, 30, 20, 0.01, 'm', 'chat')`,
		requestID, clientID).Scan(&outcome, &used); err != nil {
		t.Fatalf("commit as app_runtime: %v", err)
	}
	if outcome != "committed" || used != 50 {
		t.Fatalf("commit outcome=%s used=%d want committed/50", outcome, used)
	}
	if _, err := tx.Exec(ctx, `SELECT private.record_usage($1::uuid, 10, 0, 0.01, 'm', 'business')`, clientID); err != nil {
		t.Fatalf("legacy non-reserved writer as app_runtime: %v", err)
	}
	if err := tx.QueryRow(ctx, `SELECT private.quota_month_usage($1::uuid, date_trunc('month', (now() AT TIME ZONE 'UTC'))::date)`, clientID).Scan(&used); err != nil {
		t.Fatalf("aggregate as app_runtime: %v", err)
	}
	if used != 60 {
		t.Fatalf("aggregate=%d want 60", used)
	}
}
