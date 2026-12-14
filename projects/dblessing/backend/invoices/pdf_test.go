package invoices

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

func TestInvoicePDF_StaffPenyewaAndForeign(t *testing.T) {
	h := setup(t)
	leaseID, penyewaID := seedLeaseSQL(t, h, h.schemaA, tenantA, "2026-12-01", 1500000)
	ctx := context.Background()
	var invoiceID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'Lt.1 · 101','2026-12-01'::date,'2026-12-31'::date,'2026-12-05'::date,1500000,'issued')
		 RETURNING id::text`, testutil.Table(h.schemaA, "dblessing_invoices")),
		tenantA, leaseID, penyewaID).Scan(&invoiceID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, invoice_id, kind, label, amount_idr) VALUES ($1,$2::uuid,'rent','Sewa Lt.1 · 101',1500000)`,
		testutil.Table(h.schemaA, "dblessing_invoice_items")), tenantA, invoiceID); err != nil {
		t.Fatal(err)
	}

	// Staff downloads; disposition carries the TGH number.
	srv := httptest.NewServer(h.router)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/invoices/"+invoiceID+"/pdf", nil)
	req.Header.Set("X-Session-Token", h.tokStaffA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body := make([]byte, 4)
	_, _ = resp.Body.Read(body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("staff pdf code=%d", resp.StatusCode)
	}
	if string(body) != "%PDF" {
		t.Fatalf("staff pdf body=%q want %%PDF", string(body))
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "TGH-202612-") {
		t.Fatalf("disposition=%q want TGH-202612-...", cd)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("cache-control=%q", cc)
	}

	// Owner of the invoice (penyewa) downloads too.
	code, _, raw := doReq(t, h.router, "GET", "/invoices/"+invoiceID+"/pdf", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || !strings.HasPrefix(raw, "%PDF") {
		t.Fatalf("penyewa pdf code=%d body=%s", code, raw[:min(60, len(raw))])
	}

	// Cross-tenant: owner B gets 404.
	code, _, _ = doReq(t, h.router, "GET", "/invoices/"+invoiceID+"/pdf", reqOpts{session: h.tokOwnerB})
	if code != http.StatusNotFound {
		t.Fatalf("cross-tenant pdf code=%d want 404", code)
	}

	// Voided invoice still renders (status shows Dibatalkan) for staff.
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET status='void', void_reason='salah periode' WHERE id=$1::uuid`,
		testutil.Table(h.schemaA, "dblessing_invoices")), invoiceID); err != nil {
		t.Fatal(err)
	}
	code, _, raw = doReq(t, h.router, "GET", "/invoices/"+invoiceID+"/pdf", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || !strings.HasPrefix(raw, "%PDF") {
		t.Fatalf("void pdf code=%d body=%s", code, raw[:min(60, len(raw))])
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestInvoicePDF_ForeignPenyewaAndClientGates(t *testing.T) {
	h := setup(t)
	leaseID, penyewaID := seedLeaseSQL(t, h, h.schemaA, tenantA, "2026-12-01", 1200000)
	ctx := context.Background()
	var invoiceID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'Lt.1 · 101','2026-12-01'::date,'2026-12-31'::date,'2026-12-05'::date,1200000,'issued')
		 RETURNING id::text`, testutil.Table(h.schemaA, "dblessing_invoices")),
		tenantA, leaseID, penyewaID).Scan(&invoiceID); err != nil {
		t.Fatal(err)
	}

	// Same-tenant owner downloads fine.
	code, _, raw := doReq(t, h.router, "GET", "/invoices/"+invoiceID+"/pdf", reqOpts{session: h.tokOwnerA})
	if code != http.StatusOK || !strings.HasPrefix(raw, "%PDF") {
		t.Fatalf("owner pdf code=%d body=%.40s", code, raw)
	}

	// Foreign penyewa (same tenant, other invoice) → 404 oracle-safe.
	var otherID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, password_hash, role, full_name, is_active)
		 VALUES ($1,'asing@a.test','x','penyewa','Orang Asing',true) RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_users")), tenantA).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	testutil.SeedStaffSession(t, ctx, h.admin, h.schemaA, tenantA, "asing@a.test", "penyewa", "sess-inv-asing-"+invoiceID[:8])
	code, _, _ = doReq(t, h.router, "GET", "/invoices/"+invoiceID+"/pdf", reqOpts{session: "sess-inv-asing-" + invoiceID[:8]})
	if code != http.StatusNotFound {
		t.Fatalf("foreign penyewa pdf code=%d want 404", code)
	}

	// Client (integration) token → 403 (session-only surface).
	code, _, _ = doReq(t, h.router, "GET", "/invoices/"+invoiceID+"/pdf", reqOpts{client: "tok-dbinv-a"})
	if code != http.StatusForbidden {
		t.Fatalf("client pdf code=%d want 403", code)
	}
}
