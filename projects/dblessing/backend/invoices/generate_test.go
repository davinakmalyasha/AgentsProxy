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
	if code != http.StatusConflict {
		t.Fatalf("void paid code=%d want 409", code)
	}
	// Isolation: B generates nothing (no leases).
	code, m, _ = generate(t, h, h.tokOwnerB, `{"period_start":"2026-12-01","period_end":"2026-12-31"}`)
	if code != http.StatusOK || m["generated"] != float64(0) {
		t.Fatalf("B generate code=%d body=%v want 0", code, m)
	}
}

func TestInvoices_PaymentInstructions(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, qris_image_url, bank_instructions, whatsapp)
		 VALUES ($1,'https://img.example/qris.png','BCA 123 a.n. Kos','+628120000111')
		 ON CONFLICT (tenant_id) DO UPDATE SET
		   qris_image_url=EXCLUDED.qris_image_url,
		   bank_instructions=EXCLUDED.bank_instructions,
		   whatsapp=EXCLUDED.whatsapp`,
		testutil.Table(h.schemaA, "dblessing_settings")), tenantA); err != nil {
		t.Fatal(err)
	}

	code, m, raw := doReq(t, h.router, "GET", "/invoices/payment-instructions", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["qris_image_url"] != "https://img.example/qris.png" ||
		m["bank_instructions"] != "BCA 123 a.n. Kos" || m["whatsapp"] != "+628120000111" {
		t.Fatalf("penyewa instructions code=%d body=%s", code, raw)
	}
	// Staff tiers are refused: channels are penyewa-facing only.
	for _, tok := range []string{h.tokStaffA, h.tokOwnerA} {
		code, _, _ = doReq(t, h.router, "GET", "/invoices/payment-instructions", reqOpts{session: tok})
		if code != http.StatusForbidden {
			t.Fatalf("staff instructions code=%d want 403", code)
		}
	}
	// A penyewa in tenant B (no settings row) gets honest empties,
	// never tenant A's channels.
	testutil.SeedStaffSession(t, ctx, h.admin, h.schemaB, tenantB, "tenant@b.test", "penyewa", "sess-inv-b-tenant-payinstr")
	code, m, raw = doReq(t, h.router, "GET", "/invoices/payment-instructions", reqOpts{session: "sess-inv-b-tenant-payinstr"})
	if code != http.StatusOK || m["qris_image_url"] != "" || m["bank_instructions"] != "" || m["whatsapp"] != "" {
		t.Fatalf("foreign penyewa instructions code=%d body=%s", code, raw)
	}
}

func TestInvoices_SummaryExactTotals(t *testing.T) {
	h := setup(t)
	seedLeaseSQL(t, h, h.schemaA, tenantA, "2026-12-01", 1500000)
	// generate() seeds one Dec-2026 invoice for tenantA's lease.
	code, m, raw := generate(t, h, h.tokOwnerA, `{"period_start":"2026-12-01","period_end":"2026-12-31"}`)
	if code != http.StatusOK || m["generated"] != float64(1) {
		t.Fatalf("generate code=%d body=%s", code, raw)
	}
	// A second open invoice further out (seeded directly) so the
	// summary must aggregate beyond a single row.
	ctx := context.Background()
	var leaseID, userID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT lease_id::text, user_id::text FROM %s WHERE tenant_id=$1 LIMIT 1`,
		testutil.Table(h.schemaA, "dblessing_invoices")), tenantA).Scan(&leaseID, &userID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, paid_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'Lt.1 · 101','2027-01-01','2027-01-31','2027-01-05',500000,200000,'issued')`,
		testutil.Table(h.schemaA, "dblessing_invoices")), tenantA, leaseID, userID); err != nil {
		t.Fatal(err)
	}

	code, m, raw = doReq(t, h.router, "GET", "/invoices/summary", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK {
		t.Fatalf("summary code=%d body=%s", code, raw)
	}
	if m["outstanding_count"] != float64(2) {
		t.Fatalf("outstanding_count=%v want 2 body=%s", m["outstanding_count"], raw)
	}
	// Generated December invoice is a full month at the seeded
	// Rp1.500.000; the direct-seeded January invoice contributes
	// Rp300.000 remaining. Exact aggregate: 1800000.
	if m["outstanding_idr"] != float64(1800000) {
		t.Fatalf("outstanding_idr=%v want 1800000 (1500000 generated + 300000 remaining)", m["outstanding_idr"])
	}
	nearest, _ := m["nearest"].(map[string]any)
	if nearest == nil || nearest["period_start"] != "2026-12-01" {
		t.Fatalf("nearest=%v want the December invoice (earliest due)", m["nearest"])
	}
	// Staff tiers are refused.
	code, _, _ = doReq(t, h.router, "GET", "/invoices/summary", reqOpts{session: h.tokStaffA})
	if code != http.StatusForbidden {
		t.Fatalf("staff summary code=%d want 403", code)
	}
}

func TestInvoices_PatchAndForeignReadRoleGates(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	seedLeaseSQL(t, h, h.schemaA, tenantA, "2026-12-01", 1500000)
	code, m, raw := generate(t, h, h.tokOwnerA, `{"period_start":"2026-12-01","period_end":"2026-12-31"}`)
	if code != http.StatusOK || m["generated"] != float64(1) {
		t.Fatalf("generate code=%d body=%s", code, raw)
	}
	invID := m["invoice_ids"].([]any)[0].(string)

	// Pegawai and penyewa may not patch invoices (owner+step-up only).
	for _, tc := range []struct {
		name string
		o    reqOpts
	}{
		{"pegawai", reqOpts{session: h.tokStaffA, body: `{"due_date":"2026-12-10"}`}},
		{"penyewa", reqOpts{session: h.tokTenantA, body: `{"due_date":"2026-12-10"}`}},
	} {
		code, m, raw := doReq(t, h.router, "PATCH", "/invoices/"+invID, tc.o)
		if code != http.StatusForbidden {
			t.Fatalf("%s patch code=%d body=%s want 403", tc.name, code, raw)
		}
		if c, _ := m["code"].(string); c == "" {
			t.Fatalf("%s patch missing error code body=%s", tc.name, raw)
		}
	}

	// Another penyewa cannot read tenant@a.test's invoice.
	otherTok := h.tokTenantA + "-other"
	testutil.SeedStaffSession(t, ctx, h.admin, h.schemaA, tenantA, "tenant2@a.test", "penyewa", otherTok)
	code, m, raw = doReq(t, h.router, "GET", "/invoices/"+invID, reqOpts{session: otherTok})
	if code != http.StatusNotFound {
		t.Fatalf("foreign penyewa get invoice code=%d body=%s want 404", code, raw)
	}
	if c, _ := m["code"].(string); c == "" {
		t.Fatalf("foreign penyewa get missing error code body=%s", raw)
	}
}
