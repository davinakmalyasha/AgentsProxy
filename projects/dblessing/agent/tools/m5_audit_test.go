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

func seedPenyewa(t *testing.T, admin *pgxpool.Pool, schema, tenant, email string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, password_hash, role, full_name, is_active)
		 VALUES ($1,$2,'x','penyewa','Penyewa Uji',true) RETURNING id::text`,
		testutil.Table(schema, "dblessing_users")), tenant, email).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTicketTools_DB(t *testing.T) {
	_, admin, schema, tenant, pool := setupToolDB(t)
	ctx := context.Background()
	penyewaID := seedPenyewa(t, admin, schema, tenant, "ticket@test.dev")
	var ticketID string
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, user_id, type, category, title, body, priority, status)
		 VALUES ($1,$2::uuid,'maintenance','ac','AC kamar 204 mati','Tolong perbaiki, panas sekali','high','open')
		 RETURNING id::text`, testutil.Table(schema, "dblessing_tickets")),
		tenant, penyewaID).Scan(&ticketID); err != nil {
		t.Fatal(err)
	}

	list := listOpenComplaintsTool(pool)
	out := list.Run(ctx, tenant, json.RawMessage(`{}`))
	if !strings.Contains(out, ticketID) {
		t.Fatalf("list must include ticket id for chaining, out=%q", out)
	}
	if !strings.Contains(out, "AC kamar 204 mati") {
		t.Fatalf("list missing title, out=%q", out)
	}

	get := getTicketTool(pool)
	out = get.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"ticket_id":%q}`, ticketID)))
	if !strings.Contains(out, "Tolong perbaiki") {
		t.Fatalf("get_ticket missing body, out=%q", out)
	}

	reply := replyComplaintTool(pool)
	out = reply.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"ticket_id":%q,"body":"Teknisi datang besok pagi."}`, ticketID)))
	if !strings.Contains(out, "tersimpan") {
		t.Fatalf("reply out=%q", out)
	}
	var notif int
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE user_id=$1::uuid AND kind='ticket_reply'`,
		testutil.Table(schema, "dblessing_notifications")), penyewaID).Scan(&notif); err != nil {
		t.Fatal(err)
	}
	if notif != 1 {
		t.Fatalf("ticket_reply notifications=%d want 1", notif)
	}
	out = reply.Run(ctx, tenant, json.RawMessage(`{"ticket_id":"00000000-0000-0000-0000-000000000001","body":"halo"}`))
	if !strings.Contains(out, "tidak ditemukan") {
		t.Fatalf("missing ticket out=%q", out)
	}
}

func TestPendingClaimsTools_DB(t *testing.T) {
	_, admin, schema, tenant, pool := setupToolDB(t)
	ctx := context.Background()
	invoiceID, penyewaID, _ := seedLeaseInvoiceWorld(t, admin, schema, tenant, 1000000)
	var payID string
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, invoice_id, payer_user_id, amount_idr, method, status, recorded_by)
		 VALUES ($1,$2::uuid,$3::uuid,1000000,'qris','pending',$3) RETURNING id::text`,
		testutil.Table(schema, "dblessing_payments")), tenant, invoiceID, penyewaID).Scan(&payID); err != nil {
		t.Fatal(err)
	}

	list := listPendingClaimsTool(pool)
	out := list.Run(ctx, tenant, json.RawMessage(`{}`))
	if !strings.Contains(out, payID) || !strings.Contains(out, "Rp1.000.000") {
		t.Fatalf("pending list out=%q", out)
	}

	decline := declinePaymentClaimTool(pool)
	out = decline.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"payment_id":%q,"reason":"Bukti tidak terbaca"}`, payID)))
	if !strings.Contains(out, "ditolak") {
		t.Fatalf("decline out=%q", out)
	}
	out = decline.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"payment_id":%q,"reason":"lagi"}`, payID)))
	if !strings.Contains(out, "sudah tidak pending") {
		t.Fatalf("re-decline out=%q", out)
	}
	confirm := confirmPaymentClaimTool(pool)
	out = confirm.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"payment_id":%q}`, payID)))
	if !strings.Contains(out, "sudah tidak pending") {
		t.Fatalf("confirm declined claim out=%q", out)
	}
	var paid int64
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT paid_idr FROM %s WHERE id=$1::uuid`,
		testutil.Table(schema, "dblessing_invoices")), invoiceID).Scan(&paid); err != nil {
		t.Fatal(err)
	}
	if paid != 0 {
		t.Fatalf("paid=%d want 0 after decline", paid)
	}
}

func TestGetInvoiceAndDueFilters_DB(t *testing.T) {
	_, admin, schema, tenant, pool := setupToolDB(t)
	ctx := context.Background()
	invoiceID, _, _ := seedLeaseInvoiceWorld(t, admin, schema, tenant, 1500000)
	if _, err := admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, invoice_id, kind, label, amount_idr) VALUES ($1,$2::uuid,'rent','Sewa Desember',1500000)`,
		testutil.Table(schema, "dblessing_invoice_items")), tenant, invoiceID); err != nil {
		t.Fatal(err)
	}

	get := getInvoiceTool(pool)
	out := get.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"invoice_id":%q}`, invoiceID)))
	for _, want := range []string{"Penyewa", "2026-12-01", "belum bayar", "Sewa Desember", "Rp1.500.000"} {
		if !strings.Contains(out, want) {
			t.Fatalf("get_invoice missing %q, out=%q", want, out)
		}
	}

	due := listTenantsDueTool(pool)
	out = due.Run(ctx, tenant, json.RawMessage(`{"room_label":"101"}`))
	if !strings.Contains(out, "Penyewa") {
		t.Fatalf("due room filter out=%q", out)
	}
	out = due.Run(ctx, tenant, json.RawMessage(`{"period_start":"2027-01-01","period_end":"2027-01-31"}`))
	if !strings.Contains(out, "tidak ada tagihan belum lunas") {
		t.Fatalf("due period-outside out=%q", out)
	}
	out = get.Run(ctx, tenant, json.RawMessage(`{"invoice_id":"bukan-uuid"}`))
	if !strings.Contains(out, "UUID") {
		t.Fatalf("bad uuid out=%q", out)
	}
}

func TestRecordPaymentGuards_DB(t *testing.T) {
	_, admin, schema, tenant, pool := setupToolDB(t)
	ctx := context.Background()
	invoiceID, penyewaID, leaseID := seedLeaseInvoiceWorld(t, admin, schema, tenant, 1000000)
	tool := recordRentPaymentTool(pool)

	out := tool.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1000,"method":"cash"}`, invoiceID)))
	if !strings.Contains(out, "idempotency_key wajib") {
		t.Fatalf("missing key out=%q", out)
	}
	out = tool.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1000,"idempotency_key":"k1"}`, invoiceID)))
	if !strings.Contains(out, "method wajib") {
		t.Fatalf("missing method out=%q", out)
	}

	// Full record, then same key on a DIFFERENT invoice must fail loudly.
	out = tool.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1000000,"method":"cash","idempotency_key":"shared-key"}`, invoiceID)))
	if !strings.Contains(out, "tercatat") {
		t.Fatalf("full record out=%q", out)
	}
	var invoice2 string
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'Lt.1 · 101','2027-01-01'::date,'2027-01-31'::date,'2027-01-05'::date,1000000,'issued') RETURNING id::text`,
		testutil.Table(schema, "dblessing_invoices")), tenant, leaseID, penyewaID).Scan(&invoice2); err != nil {
		t.Fatal(err)
	}
	out = tool.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1000000,"method":"cash","idempotency_key":"shared-key"}`, invoice2)))
	if !strings.Contains(out, "sudah dipakai pembayaran lain") {
		t.Fatalf("cross-invoice key reuse out=%q", out)
	}
	var paid2 int64
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT paid_idr FROM %s WHERE id=$1::uuid`,
		testutil.Table(schema, "dblessing_invoices")), invoice2).Scan(&paid2); err != nil {
		t.Fatal(err)
	}
	if paid2 != 0 {
		t.Fatalf("invoice2 paid=%d want 0 (mismatch must not record)", paid2)
	}

	// Void invoice refuses payment.
	if _, err := admin.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET status='void' WHERE id=$1::uuid`,
		testutil.Table(schema, "dblessing_invoices")), invoice2); err != nil {
		t.Fatal(err)
	}
	out = tool.Run(ctx, tenant, json.RawMessage(fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1000,"method":"cash","idempotency_key":"void-key"}`, invoice2)))
	if !strings.Contains(out, "dibatalkan") {
		t.Fatalf("void invoice out=%q", out)
	}
}

func TestGenerateGuards_DB(t *testing.T) {
	_, admin, schema, tenant, pool := setupToolDB(t)
	ctx := context.Background()
	tool := generateMonthlyInvoicesTool(pool)

	out := tool.Run(ctx, tenant, json.RawMessage(`{"period_start":"2026-01-01","period_end":"2026-12-31"}`))
	if !strings.Contains(out, "terlalu panjang") {
		t.Fatalf("year period out=%q", out)
	}

	// Pro-rata: lease starts Dec 16, period Dec 1-31 (31 days),
	// rent 3.100.000 -> 16/31 -> Rp1.600.000.
	penyewaID := seedPenyewa(t, admin, schema, tenant, "prorata@test.dev")
	var typeID, roomID string
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, base_price_idr) VALUES ($1,'Tipe A',3100000) RETURNING id::text`,
		testutil.Table(schema, "dblessing_room_types")), tenant).Scan(&typeID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, room_type_id, floor, room_number, status)
		 VALUES ($1,$2::uuid,1,'102','occupied') RETURNING id::text`,
		testutil.Table(schema, "dblessing_rooms")), tenant, typeID).Scan(&roomID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, user_id, room_id, start_date, monthly_rent_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'2026-12-16'::date,3100000,'active')`,
		testutil.Table(schema, "dblessing_leases")), tenant, penyewaID, roomID); err != nil {
		t.Fatal(err)
	}
	out = tool.Run(ctx, tenant, json.RawMessage(`{"period_start":"2026-12-01","period_end":"2026-12-31"}`))
	if !strings.Contains(out, "1 tagihan dibuat") {
		t.Fatalf("pro-rata generate out=%q", out)
	}
	var total int64
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT total_idr FROM %s WHERE user_id=$1::uuid`,
		testutil.Table(schema, "dblessing_invoices")), penyewaID).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 1600000 {
		t.Fatalf("pro-rata total=%d want 1600000", total)
	}
}
