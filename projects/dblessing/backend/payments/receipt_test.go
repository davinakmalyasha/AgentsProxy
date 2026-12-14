package payments

import (
	"context"
	"fmt"
	"net/http"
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
