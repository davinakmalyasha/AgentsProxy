package db

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestStaffMFADefinerLifecycle(t *testing.T) {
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
	const tenant = "mfa-test"
	cleanup := func() {
		_, _ = admin.Exec(context.Background(), `DELETE FROM public.staff_mfa WHERE tenant_id=$1`, tenant)
		_, _ = admin.Exec(context.Background(), `DELETE FROM public.clients WHERE tenant_id=$1`, tenant)
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := admin.Exec(ctx,
		`INSERT INTO clients (name, tenant_id, token_hash, monthly_quota_tokens, status)
		 VALUES ('MFA test',$1,'mfa-test-hash',1000000,'active')`, tenant); err != nil {
		t.Fatal(err)
	}

	c, err := admin.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := c.Exec(ctx, "SET ROLE auth_runtime"); err != nil {
		t.Fatal(err)
	}
	defer c.Exec(context.Background(), "RESET ROLE")

	ciphertextInput := make([]byte, 48)
	if _, err := c.Exec(ctx,
		`SELECT private.staff_mfa_upsert($1,'user-1',$2::bytea,'["recovery-hash"]'::jsonb,false,NULL)`,
		tenant, ciphertextInput); err != nil {
		t.Fatal(err)
	}
	var enabled pgtype.Timestamptz
	var ciphertext []byte
	if err := c.QueryRow(ctx,
		`SELECT enabled_at, secret_ciphertext FROM private.staff_mfa_get($1,'user-1')`, tenant).
		Scan(&enabled, &ciphertext); err != nil {
		t.Fatal(err)
	}
	if enabled.Valid || len(ciphertext) != 48 {
		t.Fatalf("pending enrollment = enabled:%v ciphertext:%v", enabled.Valid, ciphertext)
	}

	if _, err := c.Exec(ctx,
		`SELECT private.staff_mfa_upsert($1,'user-1',$2::bytea,'["recovery-hash"]'::jsonb,true,100)`,
		tenant, ciphertextInput); err != nil {
		t.Fatal(err)
	}
	var ok bool
	if err := c.QueryRow(ctx,
		`SELECT private.staff_mfa_consume_step($1,'user-1',101)`, tenant).Scan(&ok); err != nil || !ok {
		t.Fatalf("consume step = %v, %v", ok, err)
	}
	if err := c.QueryRow(ctx,
		`SELECT private.staff_mfa_consume_step($1,'user-1',101)`, tenant).Scan(&ok); err != nil || ok {
		t.Fatalf("replayed step = %v, %v", ok, err)
	}
	if err := c.QueryRow(ctx,
		`SELECT private.staff_mfa_consume_recovery($1,'user-1','recovery-hash')`, tenant).Scan(&ok); err != nil || !ok {
		t.Fatalf("consume recovery = %v, %v", ok, err)
	}
	if err := c.QueryRow(ctx,
		`SELECT private.staff_mfa_consume_recovery($1,'user-1','recovery-hash')`, tenant).Scan(&ok); err != nil || ok {
		t.Fatalf("replayed recovery = %v, %v", ok, err)
	}
	if _, err := c.Exec(ctx, `SELECT private.staff_mfa_disable($1,'user-1')`, tenant); err != nil {
		t.Fatal(err)
	}
}
