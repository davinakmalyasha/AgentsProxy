package db

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestAgentApprovalCapabilityLifecycle(t *testing.T) {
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
	const tenant = "approval-test"
	cleanup := func() {
		_, _ = admin.Exec(context.Background(),
			`DELETE FROM public.agent_tool_approvals WHERE tenant_id = $1`, tenant)
		_, _ = admin.Exec(context.Background(),
			`DELETE FROM public.clients WHERE tenant_id = $1`, tenant)
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := admin.Exec(ctx,
		`INSERT INTO clients (name, tenant_id, token_hash, monthly_quota_tokens, status)
		 VALUES ('Approval test', $1, 'approval-test-hash', 1000000, 'active')`, tenant); err != nil {
		t.Fatal(err)
	}
	var clientID string
	if err := admin.QueryRow(ctx, `SELECT id::text FROM clients WHERE tenant_id=$1`, tenant).Scan(&clientID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx,
		`SELECT private.record_usage($1::uuid, 10, 5, 0.001, 'test-model', 'agent')`, clientID); err != nil {
		t.Fatalf("agent usage kind: %v", err)
	}

	c, err := admin.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := c.Exec(ctx, "SET ROLE app_runtime"); err != nil {
		t.Fatal(err)
	}
	defer c.Exec(context.Background(), "RESET ROLE")

	create := func(args, hash, ttl string) string {
		t.Helper()
		var id string
		if err := c.QueryRow(ctx,
			`SELECT private.agent_approval_create($1,'owner@example.com','owner','topup_member',$2::jsonb,$3,$4::interval)::text`,
			tenant, args, hash, ttl).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	consume := func(id, hash string) string {
		t.Helper()
		var status string
		if err := c.QueryRow(ctx,
			`SELECT private.agent_approval_consume($1::uuid,$2,'owner@example.com','owner','topup_member',$3)`,
			id, tenant, hash).Scan(&status); err != nil {
			t.Fatal(err)
		}
		return status
	}

	args := `{"member_id":"00000000-0000-0000-0000-000000000001","amount":100}`
	hash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	id := create(args, hash, "5 minutes")
	if got := consume(id, hash); got != "pending" {
		t.Fatalf("before approval = %q want pending", got)
	}
	if got := consume(id, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"); got != "mismatch" {
		t.Fatalf("wrong args = %q want mismatch", got)
	}
	var changed bool
	if _, err := c.Exec(ctx, "RESET ROLE"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "SET ROLE platform_admin"); err != nil {
		t.Fatal(err)
	}
	if err := c.QueryRow(ctx,
		`SELECT private.agent_approval_decide($1::uuid,$2,'approver@example.com','approved')`, id, tenant).Scan(&changed); err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("approval decision failed")
	}
	if _, err := c.Exec(ctx, "RESET ROLE"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "SET ROLE app_runtime"); err != nil {
		t.Fatal(err)
	}
	if got := consume(id, hash); got != "ok" {
		t.Fatalf("approved consume = %q want ok", got)
	}
	if got := consume(id, hash); got != "consumed" {
		t.Fatalf("second consume = %q want consumed", got)
	}

	expID := create(args, hash, "1 millisecond")
	time.Sleep(10 * time.Millisecond)
	if got := consume(expID, hash); got != "expired" {
		t.Fatalf("expired consume = %q want expired", got)
	}
}
