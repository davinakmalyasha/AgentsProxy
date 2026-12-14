package dblessingkost

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

// seedLeaseInvoiceWorld creates penyewa+type+room+lease and returns ids.
func seedLeaseInvoiceWorld(t *testing.T, admin *pgxpool.Pool, schema, tenant string, rent int64) (invoiceID, penyewaID, leaseID string) {
	t.Helper()
	ctx := context.Background()
	var typeID, roomID string
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, password_hash, role, full_name, is_active)
		 VALUES ($1,'p@test.dev','x','penyewa','Penyewa',true) RETURNING id::text`,
		testutil.Table(schema, "dblessing_users")), tenant).Scan(&penyewaID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, base_price_idr) VALUES ($1,'Tipe A',$2) RETURNING id::text`,
		testutil.Table(schema, "dblessing_room_types")), tenant, rent).Scan(&typeID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, room_type_id, floor, room_number, status)
		 VALUES ($1,$2::uuid,1,'101','occupied') RETURNING id::text`,
		testutil.Table(schema, "dblessing_rooms")), tenant, typeID).Scan(&roomID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, user_id, room_id, start_date, monthly_rent_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'2026-12-01'::date,$4,'active') RETURNING id::text`,
		testutil.Table(schema, "dblessing_leases")), tenant, penyewaID, roomID, rent).Scan(&leaseID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'Lt.1 · 101','2026-12-01'::date,'2026-12-31'::date,'2026-12-05'::date,$4,'issued')
		 RETURNING id::text`,
		testutil.Table(schema, "dblessing_invoices")), tenant, leaseID, penyewaID, rent).Scan(&invoiceID); err != nil {
		t.Fatal(err)
	}
	return invoiceID, penyewaID, leaseID
}

func TestRecordRentPaymentTool_DB(t *testing.T) {
	_, admin, schema, tenant, pool := setupToolDB(t)
	ctx := context.Background()
	invoiceID, _, _ := seedLeaseInvoiceWorld(t, admin, schema, tenant, 1500000)

	tool := recordRentPaymentTool(pool)
	args := fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1500000,"method":"cash","idempotency_key":"agent-test-1"}`, invoiceID)
	out := tool.Run(ctx, tenant, json.RawMessage(args))
	if !strings.Contains(out, "tercatat") {
		t.Fatalf("record out=%q", out)
	}
	out = tool.Run(ctx, tenant, json.RawMessage(args))
	if !strings.Contains(out, "sudah tercatat") {
		t.Fatalf("dedupe out=%q", out)
	}
	var paid int64
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT paid_idr FROM %s WHERE id=$1::uuid`,
		testutil.Table(schema, "dblessing_invoices")), invoiceID).Scan(&paid); err != nil {
		t.Fatal(err)
	}
	if paid != 1500000 {
		t.Fatalf("paid=%d want 1500000 (incremented once)", paid)
	}
	out = tool.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1,"method":"cash","idempotency_key":"agent-test-2"}`, invoiceID)))
	if !strings.Contains(out, "melebihi sisa tagihan") {
		t.Fatalf("overpay out=%q", out)
	}
	// Audit actor is the agent marker.
	var auditRows int
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE action='payment.record_agent' AND actor_user_id='agent'`,
		testutil.Table(schema, "dblessing_audit_log"))).Scan(&auditRows); err != nil {
		t.Fatal(err)
	}
	if auditRows != 1 {
		t.Fatalf("agent audit rows=%d want 1", auditRows)
	}
}

func TestGenerateInvoicesTool_DB(t *testing.T) {
	_, admin, schema, tenant, pool := setupToolDB(t)
	ctx := context.Background()
	// Lease without invoice (reuse world builder then delete its invoice is
	// wasteful; instead build lease-only via the same SQL shape):
	var penyewaID, typeID, roomID string
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, password_hash, role, full_name, is_active)
		 VALUES ($1,'g@test.dev','x','penyewa','G',true) RETURNING id::text`,
		testutil.Table(schema, "dblessing_users")), tenant).Scan(&penyewaID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, base_price_idr) VALUES ($1,'Tipe A',1000000) RETURNING id::text`,
		testutil.Table(schema, "dblessing_room_types")), tenant).Scan(&typeID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, room_type_id, floor, room_number, status)
		 VALUES ($1,$2::uuid,1,'101','occupied') RETURNING id::text`,
		testutil.Table(schema, "dblessing_rooms")), tenant, typeID).Scan(&roomID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, user_id, room_id, start_date, monthly_rent_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'2026-12-01'::date,1000000,'active')`,
		testutil.Table(schema, "dblessing_leases")), tenant, penyewaID, roomID); err != nil {
		t.Fatal(err)
	}

	tool := generateMonthlyInvoicesTool(pool)
	out := tool.Run(ctx, tenant, json.RawMessage(`{"period_start":"2026-12-01","period_end":"2026-12-31"}`))
	if !strings.Contains(out, "1 tagihan dibuat") || !strings.Contains(out, "0 dilewati") {
		t.Fatalf("generate out=%q", out)
	}
	out = tool.Run(ctx, tenant, json.RawMessage(`{"period_start":"2026-12-01","period_end":"2026-12-31"}`))
	if !strings.Contains(out, "0 tagihan dibuat") || !strings.Contains(out, "1 dilewati") {
		t.Fatalf("regen out=%q", out)
	}
}

func TestConfirmPaymentClaimTool_DB(t *testing.T) {
	_, admin, schema, tenant, pool := setupToolDB(t)
	ctx := context.Background()
	invoiceID, penyewaID, _ := seedLeaseInvoiceWorld(t, admin, schema, tenant, 1000000)

	// Pending claim inserted directly (tool approves it).
	var payID string
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, invoice_id, payer_user_id, amount_idr, method, status, recorded_by)
		 VALUES ($1,$2::uuid,$3::uuid,1000000,'qris','pending',$3) RETURNING id::text`,
		testutil.Table(schema, "dblessing_payments")), tenant, invoiceID, penyewaID).Scan(&payID); err != nil {
		t.Fatal(err)
	}
	tool := confirmPaymentClaimTool(pool)
	out := tool.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"payment_id":%q}`, payID)))
	if !strings.Contains(out, "disetujui") {
		t.Fatalf("confirm out=%q", out)
	}
	var paid int64
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT paid_idr FROM %s WHERE id=$1::uuid`,
		testutil.Table(schema, "dblessing_invoices")), invoiceID).Scan(&paid); err != nil {
		t.Fatal(err)
	}
	if paid != 1000000 {
		t.Fatalf("paid=%d want 1000000", paid)
	}
	// Re-confirm refused.
	out = tool.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"payment_id":%q}`, payID)))
	if !strings.Contains(out, "sudah tidak pending") {
		t.Fatalf("reconfirm out=%q", out)
	}
}
