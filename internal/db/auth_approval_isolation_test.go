package db

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/testsafety"
)

const isolationMFAEncryptedSize = 48

type isolationFixture struct {
	pool      *Pool
	ctx       context.Context
	tenantA   string
	tenantB   string
	userID    string
	sessionID string
}

func setupAuthApprovalIsolation(t *testing.T) isolationFixture {
	t.Helper()
	testsafety.RequireLocal(t)
	dsn := migrateDSN()
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	pool, err := NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	f := isolationFixture{
		pool: pool, ctx: ctx, tenantA: "auth-isolation-a", tenantB: "auth-isolation-b",
		userID: "11111111-1111-1111-1111-111111111111", sessionID: "session-a",
	}
	cleanup := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = pool.Exec(cctx, `DELETE FROM public.agent_tool_approvals WHERE tenant_id IN ($1,$2)`, f.tenantA, f.tenantB)
		_, _ = pool.Exec(cctx, `DELETE FROM public.staff_mfa_enrollment_capabilities WHERE tenant_id IN ($1,$2)`, f.tenantA, f.tenantB)
		_, _ = pool.Exec(cctx, `DELETE FROM public.staff_mfa WHERE tenant_id IN ($1,$2)`, f.tenantA, f.tenantB)
		_, _ = pool.Exec(cctx, `DELETE FROM public.auth_audit_log WHERE tenant_id IN ($1,$2)`, f.tenantA, f.tenantB)
		_, _ = pool.Exec(cctx, `DELETE FROM public.clients WHERE tenant_id IN ($1,$2)`, f.tenantA, f.tenantB)
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.clients (name, tenant_id, token_hash, monthly_quota_tokens, status)
		 VALUES ('isolation A',$1,'isolation-a-hash',1000000,'active'),
		        ('isolation B',$2,'isolation-b-hash',1000000,'active')`, f.tenantA, f.tenantB); err != nil {
		t.Fatal(err)
	}
	return f
}

func withIsolationRole(t *testing.T, pool *Pool, role string, fn func(*pgxpool.Conn)) {
	t.Helper()
	c, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := c.Exec(context.Background(), "SET ROLE "+role); err != nil {
		t.Fatal(err)
	}
	defer c.Exec(context.Background(), "RESET ROLE")
	fn(c)
}

func requireSQLState(t *testing.T, err error, state string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected SQLSTATE %s, got success", state)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != state {
		t.Fatalf("error = %v, want SQLSTATE %s", err, state)
	}
}

func TestMFAOnlyAuthRuntimeCanExecuteDefiners(t *testing.T) {
	f := setupAuthApprovalIsolation(t)
	var authLogin, authBypass bool
	if err := f.pool.QueryRow(f.ctx,
		`SELECT rolcanlogin, rolbypassrls FROM pg_roles WHERE rolname='auth_runtime'`).Scan(&authLogin, &authBypass); err != nil {
		t.Fatal(err)
	}
	if !authLogin || authBypass {
		t.Fatalf("auth_runtime login=%v bypassrls=%v", authLogin, authBypass)
	}

	mfaFunctions := []string{
		"private.staff_mfa_get(text,text)",
		"private.staff_mfa_upsert(text,text,bytea,jsonb,boolean,bigint)",
		"private.staff_mfa_consume_step(text,text,bigint)",
		"private.staff_mfa_consume_recovery(text,text,text)",
		"private.staff_mfa_disable(text,text)",
		"private.staff_mfa_enrollment_create(text,text,text,text,interval)",
		"private.staff_mfa_enrollment_get(text,text)",
		"private.staff_mfa_enrollment_consume(text,text)",
	}
	for _, fn := range mfaFunctions {
		var appAllowed, authAllowed bool
		if err := f.pool.QueryRow(f.ctx,
			`SELECT has_function_privilege('app_runtime',$1,'EXECUTE'),
			        has_function_privilege('auth_runtime',$1,'EXECUTE')`, fn).Scan(&appAllowed, &authAllowed); err != nil {
			t.Fatal(err)
		}
		if appAllowed || !authAllowed {
			t.Errorf("%s privileges app=%v auth=%v", fn, appAllowed, authAllowed)
		}
	}

	ciphertext := bytes.Repeat([]byte{0x5a}, isolationMFAEncryptedSize)
	hash := strings.Repeat("a", 64)
	withIsolationRole(t, f.pool, "auth_runtime", func(c *pgxpool.Conn) {
		if _, err := c.Exec(f.ctx,
			`SELECT private.staff_mfa_upsert($1,$2,$3::bytea,'[]'::jsonb,false,NULL)`,
			f.tenantA, f.userID, ciphertext); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := c.QueryRow(f.ctx,
			`SELECT octet_length(secret_ciphertext) FROM private.staff_mfa_get($1,$2)`,
			f.tenantA, f.userID).Scan(&n); err != nil || n != isolationMFAEncryptedSize {
			t.Fatalf("auth get ciphertext=%d err=%v", n, err)
		}
		if _, err := c.Exec(f.ctx,
			`SELECT private.staff_mfa_upsert($1,$2,$3::bytea,$4::jsonb,true,100)`,
			f.tenantA, f.userID, ciphertext, `["`+hash+`"]`); err != nil {
			t.Fatal(err)
		}
		var ok bool
		if err := c.QueryRow(f.ctx, `SELECT private.staff_mfa_consume_step($1,$2,101)`, f.tenantA, f.userID).Scan(&ok); err != nil || !ok {
			t.Fatalf("auth consume step=%v err=%v", ok, err)
		}
		if err := c.QueryRow(f.ctx, `SELECT private.staff_mfa_consume_recovery($1,$2,$3)`, f.tenantA, f.userID, hash).Scan(&ok); err != nil || !ok {
			t.Fatalf("auth consume recovery=%v err=%v", ok, err)
		}
		if _, err := c.Exec(f.ctx,
			`SELECT private.staff_mfa_enrollment_create($1,$2,$3,'enroll',interval '5 minutes')`,
			f.tenantA, f.userID, hash); err != nil {
			t.Fatal(err)
		}
		var gotTenant string
		if err := c.QueryRow(f.ctx,
			`SELECT tenant_id FROM private.staff_mfa_enrollment_consume($1,'enroll')`, hash).Scan(&gotTenant); err != nil || gotTenant != f.tenantA {
			t.Fatalf("enrollment consume tenant=%q err=%v", gotTenant, err)
		}
		if err := c.QueryRow(f.ctx,
			`SELECT tenant_id FROM private.staff_mfa_enrollment_consume($1,'enroll')`, hash).Scan(&gotTenant); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("replayed enrollment consume err=%v, want no rows", err)
		}
		if _, err := c.Exec(f.ctx, `SELECT private.staff_mfa_disable($1,$2)`, f.tenantA, f.userID); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Exec(f.ctx,
			`INSERT INTO public.auth_audit_log (tenant_id,subject_hash,event,result)
			 VALUES ($1,'auth-runtime-hash','mfa','mfa_required')`, f.tenantA); err != nil {
			t.Fatalf("auth_runtime audit insert: %v", err)
		}
		err := c.QueryRow(f.ctx, `SELECT count(*) FROM public.auth_audit_log`).Scan(&n)
		requireSQLState(t, err, "42501")
	})

	if _, err := f.pool.Exec(f.ctx,
		`INSERT INTO public.auth_audit_log (tenant_id,subject_hash,event,result)
		 VALUES ($1,'invalid-result-hash','mfa','not_in_vocabulary')`, f.tenantA); err != nil {
		requireSQLState(t, err, "23514")
	} else {
		t.Fatal("auth audit accepted a result outside migration 109 vocabulary")
	}

	withIsolationRole(t, f.pool, "app_runtime", func(c *pgxpool.Conn) {
		_, err := c.Exec(f.ctx, `SELECT private.staff_mfa_get($1,$2)`, f.tenantA, f.userID)
		requireSQLState(t, err, "42501")
		_, err = c.Exec(f.ctx,
			`SELECT private.staff_mfa_upsert($1,$2,$3::bytea,'[]'::jsonb,false,NULL)`,
			f.tenantB, f.userID, ciphertext)
		requireSQLState(t, err, "42501")
		_, err = c.Exec(f.ctx, `SELECT private.staff_mfa_disable($1,$2)`, f.tenantA, f.userID)
		requireSQLState(t, err, "42501")
		_, err = c.Exec(f.ctx, `SELECT private.staff_mfa_consume_step($1,$2,101)`, f.tenantA, f.userID)
		requireSQLState(t, err, "42501")
		_, err = c.Exec(f.ctx, `SELECT * FROM public.staff_mfa WHERE tenant_id=$1`, f.tenantA)
		requireSQLState(t, err, "42501")
	})

	// The database rejects every non-48-byte ciphertext before it can become an
	// enabled empty-key TOTP record.
	for _, n := range []int{0, 1, 47, 49} {
		_, err := f.pool.Exec(f.ctx,
			`SELECT private.staff_mfa_upsert($1,$2,$3::bytea,'[]'::jsonb,false,NULL)`,
			f.tenantB, f.userID, make([]byte, n))
		if err == nil {
			t.Errorf("MFA ciphertext length %d was accepted", n)
		}
	}
	_, err := f.pool.Exec(f.ctx,
		`INSERT INTO public.staff_mfa (tenant_id,user_id,secret_ciphertext,enabled_at)
		 VALUES ($1,$2,NULL,now())`, f.tenantB, f.userID)
	requireSQLState(t, err, "23514")
}

func TestApprovalIsolationAndAtomicDeduplication(t *testing.T) {
	f := setupAuthApprovalIsolation(t)
	args := `{"amount":100,"member_id":"member-a"}`
	argsHash := strings.Repeat("b", 64)
	create := func(c *pgxpool.Conn, tenant string) string {
		t.Helper()
		var id string
		if err := c.QueryRow(f.ctx,
			`SELECT private.agent_approval_create($1,$2,$3,'topup_member',$4::jsonb,$5,interval '5 minutes')::text`,
			tenant, f.userID, f.sessionID, args, argsHash).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	var idA, idB string
	withIsolationRole(t, f.pool, "app_runtime", func(c *pgxpool.Conn) {
		idA = create(c, f.tenantA)
		if again := create(c, f.tenantA); again != idA {
			t.Fatalf("duplicate active approval id=%s want %s", again, idA)
		}
		idB = create(c, f.tenantB)
		_, err := c.Exec(f.ctx, `SELECT private.agent_approval_list($1)`, f.tenantA)
		requireSQLState(t, err, "42501")
		_, err = c.Exec(f.ctx,
			`SELECT private.agent_approval_decide($1::uuid,$2,'owner@test.dev','approved')`, idA, f.tenantA)
		requireSQLState(t, err, "42501")
	})

	// Concurrent creators must all observe the same active capability.
	const workers = 8
	ids := make(chan string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := f.pool.Acquire(f.ctx)
			if err != nil {
				errs <- err
				return
			}
			defer c.Release()
			if _, err := c.Exec(f.ctx, "SET ROLE app_runtime"); err != nil {
				errs <- err
				return
			}
			defer c.Exec(context.Background(), "RESET ROLE")
			var id string
			if err := c.QueryRow(f.ctx,
				`SELECT private.agent_approval_create($1,$2,$3,'topup_member',$4::jsonb,$5,interval '5 minutes')::text`,
				f.tenantA, f.userID, f.sessionID, args, argsHash).Scan(&id); err != nil {
				errs <- err
				return
			}
			ids <- id
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Errorf("concurrent approval create: %v", err)
	}
	for id := range ids {
		if id != idA {
			t.Errorf("concurrent approval id=%s want %s", id, idA)
		}
	}
	var active int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM public.agent_tool_approvals
		  WHERE tenant_id=$1 AND user_id=$2 AND session_id=$3 AND tool_name='topup_member'
		    AND args_hash=$4 AND status IN ('pending','approved')`,
		f.tenantA, f.userID, f.sessionID, argsHash).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("active duplicate approvals=%d, want 1", active)
	}

	withIsolationRole(t, f.pool, "platform_admin", func(c *pgxpool.Conn) {
		rows, err := c.Query(f.ctx, `SELECT id::text FROM private.agent_approval_list($1)`, f.tenantA)
		if err != nil {
			t.Fatal(err)
		}
		var listed []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			listed = append(listed, id)
		}
		rows.Close()
		if len(listed) != 1 || listed[0] != idA {
			t.Fatalf("platform approval list=%v, want [%s]", listed, idA)
		}
		var changed bool
		if err := c.QueryRow(f.ctx,
			`SELECT private.agent_approval_decide($1::uuid,$2,'owner@test.dev','approved')`, idB, f.tenantA).Scan(&changed); err != nil || changed {
			t.Fatalf("cross-tenant decide changed=%v err=%v", changed, err)
		}
		if err := c.QueryRow(f.ctx,
			`SELECT private.agent_approval_decide($1::uuid,$2,'owner@test.dev','approved')`, idA, f.tenantA).Scan(&changed); err != nil || !changed {
			t.Fatalf("tenant decide changed=%v err=%v", changed, err)
		}
		_, err = c.Exec(f.ctx, `SELECT * FROM public.agent_tool_approvals LIMIT 1`)
		requireSQLState(t, err, "42501")
	})

	withIsolationRole(t, f.pool, "app_runtime", func(c *pgxpool.Conn) {
		var status string
		if err := c.QueryRow(f.ctx,
			`SELECT private.agent_approval_consume($1::uuid,$2,$3,$4,'topup_member',$5)`,
			idB, f.tenantA, f.userID, f.sessionID, argsHash).Scan(&status); err != nil || status != "mismatch" {
			t.Fatalf("cross-tenant consume status=%q err=%v", status, err)
		}
		if err := c.QueryRow(f.ctx,
			`SELECT private.agent_approval_consume($1::uuid,$2,$3,$4,'topup_member',$5)`,
			idA, f.tenantA, f.userID, f.sessionID, argsHash).Scan(&status); err != nil || status != "ok" {
			t.Fatalf("approved consume status=%q err=%v", status, err)
		}
		if err := c.QueryRow(f.ctx,
			`SELECT private.agent_approval_consume($1::uuid,$2,$3,$4,'topup_member',$5)`,
			idA, f.tenantA, f.userID, f.sessionID, argsHash).Scan(&status); err != nil || status != "consumed" {
			t.Fatalf("replayed consume status=%q err=%v", status, err)
		}
	})
}
