package payments

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

func seedPendingPayment(t *testing.T, h *harness, invoiceID, penyewaID string) string {
	t.Helper()
	ctx := context.Background()
	var payID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, invoice_id, payer_user_id, amount_idr, method, status, recorded_by)
		 VALUES ($1,$2::uuid,$3::uuid,500000,'qris','pending',$3) RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_payments")), tenantA, invoiceID, penyewaID).Scan(&payID); err != nil {
		t.Fatal(err)
	}
	return payID
}

func TestReceipt_StaffAndPenyewaOwnOK(t *testing.T) {
	h := setup(t)
	invoiceID, _ := seedInvoiceSQL(t, h, h.schemaA, tenantA, 1000000)
	body := fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1000000,"method":"qris","idempotency_key":"rcpt-1"}`, invoiceID)
	code, pay, raw := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA, body: body})
	if code != http.StatusCreated {
		t.Fatalf("record code=%d body=%s", code, raw)
	}
	payID, _ := pay["id"].(string)
	if payID == "" {
		t.Fatalf("record pay=%v", pay)
	}

	// Staff downloads.
	code, _, raw = doReq(t, h.router, "GET", "/payments/"+payID+"/receipt", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK {
		t.Fatalf("staff receipt code=%d body=%s", code, raw[:min(120, len(raw))])
	}
	if !strings.HasPrefix(raw, "%PDF") {
		t.Fatalf("receipt body not PDF: %q", raw[:min(40, len(raw))])
	}

	// Penyewa who owns the invoice downloads the staff-recorded receipt.
	code, _, raw = doReq(t, h.router, "GET", "/payments/"+payID+"/receipt", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK {
		t.Fatalf("penyewa receipt code=%d body=%s", code, raw[:min(120, len(raw))])
	}
	if !strings.HasPrefix(raw, "%PDF") {
		t.Fatalf("penyewa receipt not PDF")
	}
}

func TestReceipt_PendingAndForeign404(t *testing.T) {
	h := setup(t)
	invoiceID, penyewaID := seedInvoiceSQL(t, h, h.schemaA, tenantA, 1000000)

	// Pending claim: staff-record path can't make pending; use a direct
	// claim via the penyewa endpoint needs a proof upload — instead
	// insert via the shared harness helper used by claim tests.
	pendingID := seedPendingPayment(t, h, invoiceID, penyewaID)
	code, _, raw := doReq(t, h.router, "GET", "/payments/"+pendingID+"/receipt", reqOpts{session: h.tokStaffA})
	if code != http.StatusConflict {
		t.Fatalf("pending receipt code=%d body=%s want 409", code, raw)
	}

	// Nonexistent (well-formed) id → 404 for staff and penyewa alike.
	code, _, _ = doReq(t, h.router, "GET", "/payments/00000000-0000-0000-0000-0000000000aa/receipt", reqOpts{session: h.tokStaffA})
	if code != http.StatusNotFound {
		t.Fatalf("missing receipt code=%d want 404", code)
	}
	code, _, _ = doReq(t, h.router, "GET", "/payments/00000000-0000-0000-0000-0000000000aa/receipt", reqOpts{session: h.tokTenantA})
	if code != http.StatusNotFound {
		t.Fatalf("penyewa missing receipt code=%d want 404", code)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Penyewa B's confirmed payment must be invisible (404) to penyewa A;
// a voided payment's receipt is 409 even for staff; success carries
// PDF disposition headers.
func TestReceipt_ForeignPenyewa404Voided409Headers(t *testing.T) {
	h := setup(t)
	invoiceID, _ := seedInvoiceSQL(t, h, h.schemaA, tenantA, 1000000)
	body := fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1000000,"method":"cash","idempotency_key":"rcpt-2"}`, invoiceID)
	code, pay, raw := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA, body: body})
	if code != http.StatusCreated {
		t.Fatalf("record code=%d body=%s", code, raw)
	}
	payID, _ := pay["id"].(string)

	// Second penyewa in tenant A with own invoice+payment.
	ctx := context.Background()
	var otherID, otherInvoice, otherPay string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, password_hash, role, full_name, is_active)
		 VALUES ($1,'other@a.test','x','penyewa','Orang Lain',true) RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_users")), tenantA).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	var typeID, roomID, leaseID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, base_price_idr) VALUES ($1,'Tipe B',900000) RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_room_types")), tenantA).Scan(&typeID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, room_type_id, floor, room_number, status)
		 VALUES ($1,$2::uuid,1,'102','occupied') RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_rooms")), tenantA, typeID).Scan(&roomID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, user_id, room_id, start_date, monthly_rent_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'2026-12-01'::date,900000,'active') RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_leases")), tenantA, otherID, roomID).Scan(&leaseID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'Lt.1 · 102','2026-12-01'::date,'2026-12-31'::date,'2026-12-05'::date,900000,'issued') RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_invoices")), tenantA, leaseID, otherID).Scan(&otherInvoice); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, invoice_id, amount_idr, method, status, recorded_by, confirmed_by, confirmed_at)
		 VALUES ($1,$2::uuid,900000,'cash','confirmed','test','test',now()) RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_payments")), tenantA, otherInvoice).Scan(&otherPay); err != nil {
		t.Fatal(err)
	}

	// Penyewa A (tokTenantA) cannot see penyewa B's receipt.
	code, _, raw = doReq(t, h.router, "GET", "/payments/"+otherPay+"/receipt", reqOpts{session: h.tokTenantA})
	if code != http.StatusNotFound {
		t.Fatalf("foreign penyewa receipt code=%d body=%s want 404", code, raw)
	}
	// Staff sees both.
	code, _, _ = doReq(t, h.router, "GET", "/payments/"+otherPay+"/receipt", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK {
		t.Fatalf("staff foreign receipt code=%d want 200", code)
	}

	// Voided payment → 409 for staff.
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET status='voided' WHERE id=$1::uuid`,
		testutil.Table(h.schemaA, "dblessing_payments")), payID); err != nil {
		t.Fatal(err)
	}
	code, _, raw = doReq(t, h.router, "GET", "/payments/"+payID+"/receipt", reqOpts{session: h.tokStaffA})
	if code != http.StatusConflict {
		t.Fatalf("voided receipt code=%d body=%s want 409", code, raw)
	}

	// Headers on success (raw recorder request keeps headers).
	srv := httptest.NewServer(h.router)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/payments/"+otherPay+"/receipt", nil)
	req.Header.Set("X-Session-Token", h.tokStaffA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/pdf") {
		t.Fatalf("content-type=%q want application/pdf", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "KWB-") || !strings.Contains(cd, ".pdf") {
		t.Fatalf("content-disposition=%q want KWB-*.pdf attachment", cd)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "private") || !strings.Contains(cc, "no-store") {
		t.Fatalf("cache-control=%q want private, no-store", cc)
	}
}

func TestTerbilangID_Table(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "Nol"},
		{1, "Satu"},
		{11, "Sebelas"},
		{100, "Seratus"},
		{111, "Seratus Sebelas"},
		{1000, "Seribu"},
		{1100, "Seribu Seratus"},
		{1500, "Seribu Lima Ratus"},
		{2000, "Dua Ribu"},
		{100000, "Seratus Ribu"},
		{1500000, "Satu Juta Lima Ratus Ribu"},
		{1000000000, "Satu Miliar"},
		{1500000000000, "Satu Triliun Lima Ratus Miliar"},
		{1000000000000000, "Satu Quadriliun"},
		{123456789012345678, "Seratus Dua Puluh Tiga Quadriliun Empat Ratus Lima Puluh Enam Triliun Tujuh Ratus Delapan Puluh Sembilan Miliar Dua Belas Juta Tiga Ratus Empat Puluh Lima Ribu Enam Ratus Tujuh Puluh Delapan"},
		{-1500, "Minus Seribu Lima Ratus"},
	}
	for _, c := range cases {
		if got := terbilangID(c.in); got != c.want {
			t.Errorf("terbilangID(%d) = %q want %q", c.in, got, c.want)
		}
	}
}
