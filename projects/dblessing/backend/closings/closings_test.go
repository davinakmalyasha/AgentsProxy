package closings

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

// seedCashPayments inserts confirmed cash payments confirmed "now"
// (today WIB) and one QRIS payment that must NOT count as cash.
func seedCashPayments(t *testing.T, h *harness, schema, tenant string, amountsCash []int64) {
	t.Helper()
	ctx := context.Background()
	var userID, typeID, roomID, leaseID, invoiceID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email='tenant@a.test'`,
		testutil.Table(schema, "dblessing_users"))).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, base_price_idr) VALUES ($1,'Tipe A',1000000) RETURNING id::text`,
		testutil.Table(schema, "dblessing_room_types")), tenant).Scan(&typeID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, room_type_id, floor, room_number, status)
		 VALUES ($1,$2::uuid,1,'101','occupied') RETURNING id::text`,
		testutil.Table(schema, "dblessing_rooms")), tenant, typeID).Scan(&roomID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, user_id, room_id, start_date, monthly_rent_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'2026-12-01'::date,1000000,'active') RETURNING id::text`,
		testutil.Table(schema, "dblessing_leases")), tenant, userID, roomID).Scan(&leaseID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, paid_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'Lt.1 · 101','2026-12-01'::date,'2026-12-31'::date,'2026-12-05'::date,1000000,0,'issued')
		 RETURNING id::text`,
		testutil.Table(schema, "dblessing_invoices")), tenant, leaseID, userID).Scan(&invoiceID); err != nil {
		t.Fatal(err)
	}
	for _, amt := range amountsCash {
		if _, err := h.admin.Exec(ctx, fmt.Sprintf(
			`INSERT INTO %s (tenant_id, invoice_id, amount_idr, method, status, recorded_by, confirmed_by, confirmed_at)
			 VALUES ($1,$2::uuid,$3,'cash','confirmed','seed','seed',now())`,
			testutil.Table(schema, "dblessing_payments")), tenant, invoiceID, amt); err != nil {
			t.Fatal(err)
		}
	}
	// QRIS payment same day: must not count toward expected cash.
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, invoice_id, amount_idr, method, status, recorded_by, confirmed_by, confirmed_at)
		 VALUES ($1,$2::uuid,999000,'qris','confirmed','seed','seed',now())`,
		testutil.Table(schema, "dblessing_payments")), tenant, invoiceID); err != nil {
		t.Fatal(err)
	}
}

// todayWIBDate lives in feature.go (shared with the future-date guards).

func TestClosings_CreateComputesExpectedAndDifference(t *testing.T) {
	h := setup(t)
	seedCashPayments(t, h, h.schemaA, tenantA, []int64{300000, 250000})
	today := todayWIBDate()

	code, m, raw := doReq(t, h.router, "POST", "/closings/", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"closing_date":%q,"counted_cash_idr":500000,"note":"pas"}`, today)})
	if code != http.StatusCreated {
		t.Fatalf("create code=%d body=%s", code, raw)
	}
	if m["expected_cash_idr"] != float64(550000) || m["difference_idr"] != float64(-50000) {
		t.Fatalf("closing=%v want expected 550000 diff -50000 (QRIS excluded)", m)
	}
	closingID, _ := m["id"].(string)
	// Second closing same date -> 409.
	code, _, _ = doReq(t, h.router, "POST", "/closings/", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"closing_date":%q,"counted_cash_idr":550000}`, today)})
	if code != http.StatusConflict {
		t.Fatalf("duplicate closing code=%d want 409", code)
	}
	// Submitter patches counted (recompute keeps expected).
	code, m, raw = doReq(t, h.router, "PATCH", "/closings/"+closingID, reqOpts{session: h.tokStaffA,
		body: `{"counted_cash_idr":550000}`})
	if code != http.StatusOK || m["difference_idr"] != float64(0) {
		t.Fatalf("patch code=%d body=%s", code, raw)
	}
	// Penyewa cannot close.
	code, _, _ = doReq(t, h.router, "POST", "/closings/", reqOpts{session: h.tokTenantA,
		body: fmt.Sprintf(`{"closing_date":%q,"counted_cash_idr":1}`, today)})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa closing code=%d want 403", code)
	}
	// List sees the closing.
	code, m, _ = doReq(t, h.router, "GET", "/closings/", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("list code=%d total=%v", code, m["total"])
	}
}

func TestClosings_PatchNonSubmitterAndOwner(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	today := todayWIBDate()

	code, m, raw := doReq(t, h.router, "POST", "/closings/", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"closing_date":%q,"counted_cash_idr":100000}`, today)})
	if code != http.StatusCreated {
		t.Fatalf("create closing code=%d body=%s", code, raw)
	}
	closingID, _ := m["id"].(string)

	// A second pegawai who did not submit this closing cannot edit it.
	otherStaffTok := h.tokStaffA + "-other"
	testutil.SeedStaffSession(t, ctx, h.admin, h.schemaA, tenantA, "staff2@a.test", "pegawai", otherStaffTok)
	code, m, raw = doReq(t, h.router, "PATCH", "/closings/"+closingID, reqOpts{session: otherStaffTok,
		body: `{"counted_cash_idr":120000}`})
	if code != http.StatusForbidden {
		t.Fatalf("non-submitter pegawai patch code=%d body=%s want 403", code, raw)
	}
	if c, _ := m["code"].(string); c == "" {
		t.Fatalf("non-submitter patch missing error code body=%s", raw)
	}

	// Owner may correct any closing.
	code, m, raw = doReq(t, h.router, "PATCH", "/closings/"+closingID, reqOpts{session: h.tokOwnerA,
		body: `{"counted_cash_idr":120000}`})
	if code != http.StatusOK {
		t.Fatalf("owner patch code=%d body=%s", code, raw)
	}
	if m["counted_cash_idr"] != float64(120000) || m["difference_idr"] != float64(120000) {
		t.Fatalf("owner patch closing=%v want counted/difference 120000", m)
	}
}

func TestClosings_ExpectedEndpointAndFutureGuard(t *testing.T) {
	h := setup(t)
	seedCashPayments(t, h, h.schemaA, tenantA, []int64{300000, 250000})
	today := todayWIBDate()

	code, m, raw := doReq(t, h.router, "GET", "/closings/expected?date="+today, reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["expected_cash_idr"] != float64(550000) {
		t.Fatalf("expected endpoint code=%d body=%s", code, raw)
	}

	code, _, _ = doReq(t, h.router, "GET", "/closings/expected?date=2999-01-01", reqOpts{session: h.tokStaffA})
	if code != http.StatusBadRequest {
		t.Fatalf("future expected code=%d want 400", code)
	}

	code, _, _ = doReq(t, h.router, "POST", "/closings/", reqOpts{session: h.tokStaffA,
		body: `{"closing_date":"2999-01-01","counted_cash_idr":0}`})
	if code != http.StatusBadRequest {
		t.Fatalf("future closing code=%d want 400", code)
	}
}
