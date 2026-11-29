package db

import (
	"context"
	"testing"
	"time"
)

// TestContractLegacyObjectsAreGone pins the end state of the contract
// release. The historical migrations still create the expand-side objects so
// an old binary can roll back; the final Centrum migrations remove them. A
// fresh database must therefore finish every migration with none of the
// compatibility layer left.
func TestContractLegacyObjectsAreGone(t *testing.T) {
	dsn := migrateDSN()
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping contract test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	pool, err := NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := MigrateAll(ctx, pool); err != nil {
		t.Fatalf("MigrateAll: %v", err)
	}

	var noLogin, noCreate, noSession, noPayments, noMoney, noRole, projectMoney bool
	if err := pool.QueryRow(ctx, `
		SELECT to_regprocedure('private.login_user(text,text)') IS NULL,
		       to_regprocedure('private.create_session(uuid,text,timestamp with time zone)') IS NULL,
		       to_regprocedure('private."session_user"(text)') IS NULL,
		       to_regclass('public.agent_staff_payments') IS NULL,
		       to_regprocedure('private.range_summary(text,date,date)') IS NULL,
		       NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'money_reader'),
		       to_regprocedure('project_centrum.money_range_summary(text,date,date)') IS NOT NULL
	`).Scan(&noLogin, &noCreate, &noSession, &noPayments, &noMoney, &noRole, &projectMoney); err != nil {
		t.Fatal(err)
	}
	if !noLogin || !noCreate || !noSession || !noPayments || !noMoney || !noRole || !projectMoney {
		t.Fatalf("contract state login=%v create=%v session=%v payments=%v money=%v role=%v projectMoney=%v",
			noLogin, noCreate, noSession, noPayments, noMoney, noRole, projectMoney)
	}

	// The retired scanner needed project-table access. The current session
	// resolver needs only client routing/entitlement columns: id, db_schema,
	// status, vertical, features. Token/quota/PII columns stay out of the
	// definer capability, and project tables remain unreachable.
	var projectSelect, dbSchema, tenantSelect, statusSelect, verticalSelect, featuresSelect, tokenSelect bool
	if err := pool.QueryRow(ctx, `
		SELECT has_table_privilege('auth_definer','project_centrum.sports_users','SELECT'),
		       has_column_privilege('auth_definer','public.clients','db_schema','SELECT'),
		       has_column_privilege('auth_definer','public.clients','tenant_id','SELECT'),
		       has_column_privilege('auth_definer','public.clients','status','SELECT'),
		       has_column_privilege('auth_definer','public.clients','vertical','SELECT'),
		       has_column_privilege('auth_definer','public.clients','features','SELECT'),
		       has_column_privilege('auth_definer','public.clients','token_hash','SELECT')
	`).Scan(&projectSelect, &dbSchema, &tenantSelect, &statusSelect, &verticalSelect, &featuresSelect, &tokenSelect); err != nil {
		t.Fatal(err)
	}
	if projectSelect || !dbSchema || !tenantSelect || !statusSelect || !verticalSelect || !featuresSelect || tokenSelect {
		t.Fatalf("auth_definer grants project=%v db_schema=%v tenant=%v status=%v vertical=%v features=%v token=%v",
			projectSelect, dbSchema, tenantSelect, statusSelect, verticalSelect, featuresSelect, tokenSelect)
	}

	var runtimeCreate, runtimeResolve, authCreate, authResolve bool
	if err := pool.QueryRow(ctx, `
		SELECT has_function_privilege('app_runtime',
		         'private.staff_session_create(text,uuid,text,timestamp with time zone)','EXECUTE'),
		       has_function_privilege('app_runtime',
		         'private.staff_session_resolve(text)','EXECUTE'),
		       has_function_privilege('auth_runtime',
		         'private.staff_session_create(text,uuid,text,timestamp with time zone)','EXECUTE'),
		       has_function_privilege('auth_runtime',
		         'private.staff_session_resolve_v2(text)','EXECUTE')
	`).Scan(&runtimeCreate, &runtimeResolve, &authCreate, &authResolve); err != nil {
		t.Fatal(err)
	}
	if runtimeCreate || runtimeResolve || !authCreate || !authResolve {
		t.Fatalf("session privileges app=(%v,%v) auth=(%v,%v)", runtimeCreate, runtimeResolve, authCreate, authResolve)
	}
}

// TestSecurityHardeningContract pins migration 099: public-schema roles
// cannot reach tenant/audit tables, the runtime role cannot mutate its
// own registry or ledger beyond the intended writes, the admin audit
// trail carries its immutability trigger, and the login audit exists.
func TestSecurityHardeningContract(t *testing.T) {
	dsn := migrateDSN()
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping security contract test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	pool, err := NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := MigrateAll(ctx, pool); err != nil {
		t.Fatalf("MigrateAll: %v", err)
	}

	var anonClients, authClients, rtDeleteClients, rtUpdateUsage, rtDeleteUsage bool
	var auditTrigger, loginAudit, tokenChecks bool
	if err := pool.QueryRow(ctx, `
		SELECT
		  CASE WHEN to_regrole('anon') IS NULL THEN false
		       ELSE has_table_privilege('anon','public.clients','SELECT') END,
		  CASE WHEN to_regrole('authenticated') IS NULL THEN false
		       ELSE has_table_privilege('authenticated','public.clients','SELECT') END,
		  has_table_privilege('app_runtime','public.clients','DELETE'),
		  has_table_privilege('app_runtime','public.usage','UPDATE'),
		  has_table_privilege('app_runtime','public.usage','DELETE'),
		  EXISTS (SELECT 1 FROM pg_trigger
		           WHERE tgname = 'admin_audit_log_guard'
		             AND tgrelid = 'public.admin_audit_log'::regclass
		             AND NOT tgisinternal),
		  to_regclass('public.auth_audit_log') IS NOT NULL,
		  (SELECT count(*) FROM pg_constraint
		    WHERE conrelid = 'public.usage'::regclass
		      AND conname IN ('usage_tokens_in_nonnegative',
		                      'usage_tokens_out_nonnegative',
		                      'usage_cost_nonnegative')) = 3
	`).Scan(&anonClients, &authClients, &rtDeleteClients, &rtUpdateUsage,
		&rtDeleteUsage, &auditTrigger, &loginAudit, &tokenChecks); err != nil {
		t.Fatal(err)
	}
	if anonClients || authClients {
		t.Fatalf("public API roles can read clients: anon=%v authenticated=%v", anonClients, authClients)
	}
	if rtDeleteClients || rtUpdateUsage || rtDeleteUsage {
		t.Fatalf("runtime role can mutate protected tables: clientsDelete=%v usageUpdate=%v usageDelete=%v",
			rtDeleteClients, rtUpdateUsage, rtDeleteUsage)
	}
	if !auditTrigger {
		t.Fatal("admin_audit_log immutability trigger is missing")
	}
	if !loginAudit {
		t.Fatal("auth_audit_log is missing")
	}
	if !tokenChecks {
		t.Fatal("usage CHECK constraints are missing")
	}

	var loginAuditRuntime, loginAuditInsert, loginAuditSequence bool
	if err := pool.QueryRow(ctx, `
		SELECT has_table_privilege('app_runtime','public.auth_audit_log','SELECT'),
		       has_table_privilege('app_runtime','public.auth_audit_log','INSERT'),
		       has_sequence_privilege('app_runtime','public.auth_audit_log_id_seq','USAGE')
	`).Scan(&loginAuditRuntime, &loginAuditInsert, &loginAuditSequence); err != nil {
		t.Fatal(err)
	}
	if loginAuditRuntime {
		t.Fatal("app_runtime can read the login audit trail")
	}
	if !loginAuditInsert || !loginAuditSequence {
		t.Fatalf("app_runtime cannot append login audit rows: insert=%v sequence=%v",
			loginAuditInsert, loginAuditSequence)
	}
	// Prove the grant is usable, not merely present in the catalog.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE app_runtime`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO public.auth_audit_log
		(tenant_id, subject_hash, event, result) VALUES ('contract','hash','login','success')`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("app_runtime audit insert failed: %v", err)
	}
	_ = tx.Rollback(ctx)
}

// TestAgencyTablesAreNotRuntimeAccessible pins the boundary between the
// tenant runtime and the DFD agency plane. The agency router runs on the
// admin pool; app_runtime must not be able to mint an API key, reset a
// SUPERADMIN, or read the OTP/signup tables.
func TestAgencyTablesAreNotRuntimeAccessible(t *testing.T) {
	dsn := migrateDSN()
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping agency grant test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	pool, err := NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := MigrateAll(ctx, pool); err != nil {
		t.Fatalf("MigrateAll: %v", err)
	}

	var usersSelect, usersInsert, keysSelect, otpSelect, signupSelect, clientsSelect, recordsInsert bool
	var auditSelect, auditInsert, auditSequence bool
	if err := pool.QueryRow(ctx, `
		SELECT has_table_privilege('app_runtime','public.users','SELECT'),
		       has_table_privilege('app_runtime','public.users','INSERT'),
		       has_table_privilege('app_runtime','public.api_keys','SELECT'),
		       has_table_privilege('app_runtime','public.login_otps','SELECT'),
		       has_table_privilege('app_runtime','public.signup_requests','SELECT'),
		       has_table_privilege('app_runtime','public.clients','SELECT'),
		       has_table_privilege('app_runtime','public.tenant_records','INSERT'),
		       has_table_privilege('app_runtime','public.admin_audit_log','SELECT'),
		       has_table_privilege('app_runtime','public.admin_audit_log','INSERT'),
		       has_sequence_privilege('app_runtime','public.admin_audit_log_id_seq','USAGE')
	`).Scan(&usersSelect, &usersInsert, &keysSelect, &otpSelect, &signupSelect,
		&clientsSelect, &recordsInsert, &auditSelect, &auditInsert, &auditSequence); err != nil {
		t.Fatal(err)
	}
	if usersSelect || usersInsert || keysSelect || otpSelect || signupSelect {
		t.Fatalf("app_runtime reaches agency tables: usersSelect=%v usersInsert=%v keys=%v otp=%v signup=%v",
			usersSelect, usersInsert, keysSelect, otpSelect, signupSelect)
	}
	if auditSelect || auditInsert || auditSequence {
		t.Fatalf("app_runtime reaches the admin audit trail: select=%v insert=%v sequence=%v",
			auditSelect, auditInsert, auditSequence)
	}
	if clientsSelect || !recordsInsert {
		t.Fatalf("app_runtime registry/tenant grants changed: clients=%v recordsInsert=%v (clients must be false)", clientsSelect, recordsInsert)
	}
}
