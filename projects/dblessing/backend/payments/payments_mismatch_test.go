package payments

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

// Same idempotency key reused for a different invoice/amount must
// fail loudly (409), never fake-succeed as "already recorded".
func TestPayments_StaffRecordKeyReuseMismatch(t *testing.T) {
	h := setup(t)
	inv1, penyewaID := seedInvoiceSQL(t, h, h.schemaA, tenantA, 1000000)
	// Second invoice (next period, same lease) inserted directly —
	// seedInvoiceSQL always builds room 101.
	ctx := context.Background()
	var inv2 string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, status)
		 VALUES ($1,(SELECT id FROM %s WHERE user_id=$2::uuid LIMIT 1),$2::uuid,'Lt.1 · 101','2027-01-01'::date,'2027-01-31'::date,'2027-01-05'::date,1000000,'issued')
		 RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_invoices"), testutil.Table(h.schemaA, "dblessing_leases")),
		tenantA, penyewaID).Scan(&inv2); err != nil {
		t.Fatal(err)
	}

	body1 := fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1000000,"method":"cash","idempotency_key":"reuse-1"}`, inv1)
	code, _, raw := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA, body: body1})
	if code != http.StatusCreated {
		t.Fatalf("first record code=%d body=%s", code, raw)
	}

	// Retry is fine (same invoice+amount+status) → 200 original.
	code, _, raw = doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA, body: body1})
	if code != http.StatusOK {
		t.Fatalf("exact retry code=%d body=%s want 200", code, raw)
	}

	// Same key, different invoice → 409, nothing recorded on inv2.
	body2 := fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1000000,"method":"cash","idempotency_key":"reuse-1"}`, inv2)
	code, _, raw = doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA, body: body2})
	if code != http.StatusConflict {
		t.Fatalf("cross-invoice reuse code=%d body=%s want 409", code, raw)
	}
	if got := invoicePaid(t, h, h.schemaA, inv2); got != 0 {
		t.Fatalf("inv2 paid=%d want 0", got)
	}

	// Same key, same invoice, different amount → 409 as well.
	body3 := fmt.Sprintf(`{"invoice_id":%q,"amount_idr":500000,"method":"cash","idempotency_key":"reuse-1"}`, inv1)
	code, _, raw = doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA, body: body3})
	if code != http.StatusConflict {
		t.Fatalf("amount-mismatch reuse code=%d body=%s want 409", code, raw)
	}
	if got := invoicePaid(t, h, h.schemaA, inv1); got != 1000000 {
		t.Fatalf("inv1 paid=%d want 1000000 (unchanged)", got)
	}
}
