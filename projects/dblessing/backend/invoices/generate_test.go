package invoices

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

func seedLeaseSQL(t *testing.T, h *harness, schema, tenant, startDate string, rent int64) (leaseID, penyewaID string) {
	t.Helper()
	ctx := context.Background()
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email='tenant@a.test'`,
		testutil.Table(schema, "dblessing_users"))).Scan(&penyewaID); err != nil {
		t.Fatal(err)
	}
	var typeID, roomID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, base_price_idr) VALUES ($1,'Tipe A',$2) RETURNING id::text`,
		testutil.Table(schema, "dblessing_room_types")), tenant, rent).Scan(&typeID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, room_type_id, floor, room_number, status)
		 VALUES ($1,$2::uuid,1,'101','occupied') RETURNING id::text`,
		testutil.Table(schema, "dblessing_rooms")), tenant, typeID).Scan(&roomID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, user_id, room_id, start_date, monthly_rent_idr, deposit_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,$4::date,$5,0,'active') RETURNING id::text`,
		testutil.Table(schema, "dblessing_leases")), tenant, penyewaID, roomID, startDate, rent).Scan(&leaseID); err != nil {
		t.Fatal(err)
	}
	return leaseID, penyewaID
}

func generate(t *testing.T, h *harness, session, body string) (int, map[string]any, string) {
	t.Helper()
	return doReq(t, h.router, "POST", "/invoices/generate", reqOpts{session: session, body: body})
}

func TestInvoices_GenerateIdempotentAndProRata(t *testing.T) {
	h := setup(t)
	seedLeaseSQL(t, h, h.schemaA, tenantA, "2026-12-01", 1500000)

	code, m, raw := generate(t, h, h.tokStaffA, `{"period_start":"2026-12-01","period_end":"2026-12-31"}`)
	if code != http.StatusForbidden {
		t.Fatalf("pegawai generate code=%d want 403 body=%s", code, raw)
	}
	code, m, raw = generate(t, h, h.tokOwnerA, `{"period_start":"2026-12-01","period_end":"2026-12-31"}`)
	if code != http.StatusOK || m["generated"] != float64(1) || m["skipped"] != float64(0) {
		t.Fatalf("generate code=%d body=%s", code, raw)
	}
	ids, _ := m["invoice_ids"].([]any)
	if len(ids) != 1 {
		t.Fatalf("invoice_ids=%v", ids)
	}
	// Re-run: skipped, not duplicated.
	code, m, raw = generate(t, h, h.tokOwnerA, `{"period_start":"2026-12-01","period_end":"2026-12-31"}`)
	if code != http.StatusOK || m["generated"] != float64(0) || m["skipped"] != float64(1) {
		t.Fatalf("regenerate code=%d body=%s", code, raw)
	}
	// Invoice shape: total + rent item.
	code, m, raw = doReq(t, h.router, "GET", "/invoices/"+ids[0].(string), reqOpts{session: h.tokOwnerA})
	if code != http.StatusOK {
		t.Fatalf("get invoice code=%d body=%s", code, raw)
	}
	if m["total_idr"] != float64(1500000) || m["payment_status"] != "unpaid" || m["room_label"] != "Lt.1 · 101" {
		t.Fatalf("invoice=%v", m)
	}
	items, _ := m["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items=%v want 1 rent line", items)
	}
	// Penyewa lists only own invoices.
	code, m, _ = doReq(t, h.router, "GET", "/invoices/", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("penyewa list code=%d total=%v", code, m["total"])
	}
	// Status filter unpaid.
	code, m, _ = doReq(t, h.router, "GET", "/invoices/?status=unpaid", reqOpts{session: h.tokOwnerA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("unpaid filter code=%d total=%v", code, m["total"])
	}
}

func TestInvoices_ProRataFirstMonth(t *testing.T) {
	h := setup(t)
	// Lease starts Dec 16, period is Dec 1-31 (31 days): 16 days of
	// a 3_100_000 rent = 1_600_000.
	seedLeaseSQL(t, h, h.schemaA, tenantA, "2026-12-16", 3100000)
	code, m, raw := generate(t, h, h.tokOwnerA, `{"period_start":"2026-12-01","period_end":"2026-12-31"}`)
	if code != http.StatusOK || m["generated"] != float64(1) {
		t.Fatalf("generate code=%d body=%s", code, raw)
	}
	ids, _ := m["invoice_ids"].([]any)
	code, m, raw = doReq(t, h.router, "GET", "/invoices/"+ids[0].(string), reqOpts{session: h.tokOwnerA})
	if code != http.StatusOK {
		t.Fatalf("get code=%d body=%s", code, raw)
	}
	if m["total_idr"] != float64(1600000) {
		t.Fatalf("pro-rata total=%v want 1600000 (16/31 of 3100000)", m["total_idr"])
	}
}

func TestInvoices_VoidRules(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	seedLeaseSQL(t, h, h.schemaA, tenantA, "2026-12-01", 1500000)
	code, m, raw := generate(t, h, h.tokOwnerA, `{"period_start":"2026-12-01","period_end":"2026-12-31"}`)
	if code != http.StatusOK {
		t.Fatalf("generate code=%d body=%s", code, raw)
	}
	invID := m["invoice_ids"].([]any)[0].(string)

	// Void without reason -> 400.
	code, _, _ = doReq(t, h.router, "PATCH", "/invoices/"+invID, reqOpts{session: h.tokOwnerA,
		body: `{"status":"void"}`})
	if code != http.StatusBadRequest {
		t.Fatalf("void no reason code=%d want 400", code)
	}
	// Void with reason -> 200; regeneration then creates a fresh one.
	code, m, raw = doReq(t, h.router, "PATCH", "/invoices/"+invID, reqOpts{session: h.tokOwnerA,
		body: `{"status":"void","void_reason":"salah periode"}`})
	if code != http.StatusOK || m["status"] != "void" {
		t.Fatalf("void code=%d body=%s", code, raw)
	}
	code, m, raw = generate(t, h, h.tokOwnerA, `{"period_start":"2026-12-01","period_end":"2026-12-31"}`)
	if code != http.StatusOK || m["generated"] != float64(1) {
		t.Fatalf("regen after void code=%d body=%s want generated=1", code, raw)
	}
	newID := m["invoice_ids"].([]any)[0].(string)
	// Paid invoice cannot be voided.
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET paid_idr = total_idr WHERE id=$1::uuid`,
		testutil.Table(h.schemaA, "dblessing_invoices")), newID); err != nil {
		t.Fatal(err)
	}
	code, _, _ = doReq(t, h.router, "PATCH", "/invoices/"+newID, reqOpts{session: h.tokOwnerA,
		body: `{"status":"void","void_reason":"coba"}`})
	if code != http.StatusBadRequest {
		t.Fatalf("void paid code=%d want 400", code)
	}
	// Isolation: B generates nothing (no leases).
	code, m, _ = generate(t, h, h.tokOwnerB, `{"period_start":"2026-12-01","period_end":"2026-12-31"}`)
	if code != http.StatusOK || m["generated"] != float64(0) {
		t.Fatalf("B generate code=%d body=%v want 0", code, m)
	}
}
