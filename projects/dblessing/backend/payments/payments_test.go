package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

type fakeStorage struct {
	mu    sync.Mutex
	files map[string][]byte
	types map[string]string
}

func newFakeStorage() *fakeStorage {
	return &fakeStorage{files: map[string][]byte{}, types: map[string]string{}}
}
func (f *fakeStorage) Configured() bool { return true }
func (f *fakeStorage) Put(_ context.Context, path, contentType string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]byte{}, data...)
	f.files[path] = cp
	f.types[path] = contentType
	return nil
}
func (f *fakeStorage) Delete(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, path)
	delete(f.types, path)
	return nil
}
func (f *fakeStorage) Get(_ context.Context, path string) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.files[path]
	if !ok {
		return nil, "", errProofNotFound
	}
	return b, f.types[path], nil
}

// seedInvoiceSQL builds type+room+lease+invoice directly (payments
// feature tests own money state, not the leases/invoices APIs).
func seedInvoiceSQL(t *testing.T, h *harness, schema, tenant string, rent int64) (invoiceID, penyewaID string) {
	t.Helper()
	ctx := context.Background()
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email='tenant@a.test'`,
		testutil.Table(schema, "dblessing_users"))).Scan(&penyewaID); err != nil {
		t.Fatal(err)
	}
	var typeID, roomID, leaseID string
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
		`INSERT INTO %s (tenant_id, user_id, room_id, start_date, monthly_rent_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'2026-12-01'::date,$4,'active') RETURNING id::text`,
		testutil.Table(schema, "dblessing_leases")), tenant, penyewaID, roomID, rent).Scan(&leaseID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'Lt.1 · 101','2026-12-01'::date,'2026-12-31'::date,'2026-12-05'::date,$4,'issued')
		 RETURNING id::text`,
		testutil.Table(schema, "dblessing_invoices")), tenant, leaseID, penyewaID, rent).Scan(&invoiceID); err != nil {
		t.Fatal(err)
	}
	return invoiceID, penyewaID
}

var jpegBytes = append([]byte{0xff, 0xd8, 0xff, 0xe0}, []byte("fake-jpeg-body")...)

func uploadProof(t *testing.T, h *harness, session string, invoiceID string, data []byte, filename, ctype string) (int, map[string]any, string) {
	t.Helper()
	srv := httptest.NewServer(h.router)
	defer srv.Close()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if invoiceID != "" {
		_ = mw.WriteField("invoice_id", invoiceID)
	}
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/payments/proofs", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Session-Token", session)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

func invoicePaid(t *testing.T, h *harness, schema, invoiceID string) int64 {
	t.Helper()
	var paid int64
	if err := h.admin.QueryRow(context.Background(), fmt.Sprintf(
		`SELECT paid_idr FROM %s WHERE id=$1::uuid`,
		testutil.Table(schema, "dblessing_invoices")), invoiceID).Scan(&paid); err != nil {
		t.Fatal(err)
	}
	return paid
}

func TestPayments_ClaimApproveLifecycle(t *testing.T) {
	fake := newFakeStorage()
	proofStorageOverride = fake
	t.Cleanup(func() { proofStorageOverride = nil })
	h := setup(t)
	invoiceID, _ := seedInvoiceSQL(t, h, h.schemaA, tenantA, 1500000)

	// Upload proof (penyewa).
	code, doc, raw := uploadProof(t, h, h.tokTenantA, invoiceID, jpegBytes, "bukti.jpg", "image/jpeg")
	if code != http.StatusCreated {
		t.Fatalf("upload code=%d body=%s", code, raw)
	}
	docID, _ := doc["id"].(string)
	if docID == "" {
		t.Fatalf("upload doc=%v", doc)
	}
	// Non-image content rejected by sniffing.
	code, _, _ = uploadProof(t, h, h.tokTenantA, invoiceID, []byte("hello world plain text"), "x.txt", "text/plain")
	if code != http.StatusBadRequest {
		t.Fatalf("text upload code=%d want 400", code)
	}

	claimBody := fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1500000,"method":"qris","proof_document_id":%q,"idempotency_key":"claim-1"}`, invoiceID, docID)
	code, pay, raw := doReq(t, h.router, "POST", "/payments/claims", reqOpts{session: h.tokTenantA, body: claimBody})
	if code != http.StatusCreated {
		t.Fatalf("claim code=%d body=%s", code, raw)
	}
	payID, _ := pay["id"].(string)
	if pay["status"] != "pending" {
		t.Fatalf("claim status=%v want pending", pay["status"])
	}
	if got := invoicePaid(t, h, h.schemaA, invoiceID); got != 0 {
		t.Fatalf("pending claim must not increment paid, got %d", got)
	}
	// Idempotent retry: same key -> 200, same payment.
	code, pay2, _ := doReq(t, h.router, "POST", "/payments/claims", reqOpts{session: h.tokTenantA, body: claimBody})
	if code != http.StatusOK || pay2["id"] != payID {
		t.Fatalf("dedupe claim code=%d id=%v want %s", code, pay2["id"], payID)
	}
	// Staff approves -> paid in full.
	code, pay, raw = doReq(t, h.router, "POST", "/payments/"+payID+"/approve", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || pay["status"] != "confirmed" {
		t.Fatalf("approve code=%d body=%s", code, raw)
	}
	if got := invoicePaid(t, h, h.schemaA, invoiceID); got != 1500000 {
		t.Fatalf("paid after approve=%d want 1500000", got)
	}
	// Double approve -> 409.
	code, _, _ = doReq(t, h.router, "POST", "/payments/"+payID+"/approve", reqOpts{session: h.tokStaffA})
	if code != http.StatusConflict {
		t.Fatalf("double approve code=%d want 409", code)
	}
}

func TestPayments_DeclineVoidAndGuards(t *testing.T) {
	fake := newFakeStorage()
	proofStorageOverride = fake
	t.Cleanup(func() { proofStorageOverride = nil })
	h := setup(t)
	invoiceID, _ := seedInvoiceSQL(t, h, h.schemaA, tenantA, 1000000)

	// Staff cash record + idempotency.
	body := fmt.Sprintf(`{"invoice_id":%q,"amount_idr":400000,"method":"cash","idempotency_key":"cash-1"}`, invoiceID)
	code, pay, raw := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA, body: body})
	if code != http.StatusCreated {
		t.Fatalf("staff record code=%d body=%s", code, raw)
	}
	payID, _ := pay["id"].(string)
	code, pay2, _ := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA, body: body})
	if code != http.StatusOK || pay2["id"] != payID {
		t.Fatalf("staff dedupe code=%d id=%v want %s", code, pay2["id"], payID)
	}
	if got := invoicePaid(t, h, h.schemaA, invoiceID); got != 400000 {
		t.Fatalf("paid=%d want 400000 (incremented once)", got)
	}
	// Overpay -> 400.
	code, _, _ = doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":700000,"method":"cash","idempotency_key":"over-1"}`, invoiceID)})
	if code != http.StatusBadRequest {
		t.Fatalf("overpay code=%d want 400", code)
	}
	// Penyewa cannot staff-record.
	code, _, _ = doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokTenantA,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1000,"method":"cash"}`, invoiceID)})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa staff-record code=%d want 403", code)
	}
	// Claim + decline with reason.
	_, doc, _ := uploadProof(t, h, h.tokTenantA, invoiceID, jpegBytes, "b.jpg", "image/jpeg")
	docID, _ := doc["id"].(string)
	code, pay, raw = doReq(t, h.router, "POST", "/payments/claims", reqOpts{session: h.tokTenantA,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":600000,"method":"transfer","proof_document_id":%q,"idempotency_key":"claim-2"}`, invoiceID, docID)})
	if code != http.StatusCreated {
		t.Fatalf("claim2 code=%d body=%s", code, raw)
	}
	claimID, _ := pay["id"].(string)
	code, pay, raw = doReq(t, h.router, "POST", "/payments/"+claimID+"/decline", reqOpts{session: h.tokStaffA,
		body: `{"reason":"bukti tidak terbaca"}`})
	if code != http.StatusOK || pay["status"] != "declined" || pay["declined_reason"] != "bukti tidak terbaca" {
		t.Fatalf("decline code=%d body=%s", code, raw)
	}
	// Void without a reason is refused (reason required, persisted on the row).
	code, _, _ = doReq(t, h.router, "POST", "/payments/"+payID+"/void", reqOpts{session: h.tokOwnerA})
	if code != http.StatusBadRequest {
		t.Fatalf("void-no-reason code=%d want 400", code)
	}
	// Void the confirmed cash payment (owner) -> paid decrements.
	code, pay, raw = doReq(t, h.router, "POST", "/payments/"+payID+"/void", reqOpts{session: h.tokOwnerA,
		body: `{"reason":"salah catat — dibatalkan owner"}`})
	if code != http.StatusOK || pay["status"] != "voided" || pay["void_reason"] != "salah catat — dibatalkan owner" {
		t.Fatalf("void code=%d body=%s", code, raw)
	}
	if got := invoicePaid(t, h, h.schemaA, invoiceID); got != 0 {
		t.Fatalf("paid after void=%d want 0", got)
	}
	// Download own proof works; strangers get 404.
	code2, _, _ := doReq(t, h.router, "GET", "/payments/proofs/"+docID, reqOpts{session: h.tokTenantA})
	if code2 != http.StatusOK {
		t.Fatalf("own proof download code=%d want 200", code2)
	}
	code, _, _ = doReq(t, h.router, "GET", "/payments/proofs/"+docID, reqOpts{session: h.tokOwnerB})
	// Owner B is staff in their own tenant; cross-tenant doc must 404.
	if code != http.StatusNotFound {
		t.Fatalf("cross-tenant proof download code=%d want 404", code)
	}
	// Penyewa list is forced to own payments.
	code, m, _ := doReq(t, h.router, "GET", "/payments/", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK {
		t.Fatalf("penyewa list code=%d", code)
	}
	items, _ := m["items"].([]any)
	// The penyewa sees own claims AND staff-recorded payments on
	// their own invoices (cash at the desk must be visible in the
	// tenant history), but never payments on anyone else's invoice.
	foundStaff := false
	for _, it := range items {
		row, _ := it.(map[string]any)
		if row["invoice_id"] != invoiceID {
			t.Fatalf("penyewa list leaked foreign-invoice payment: %v", row)
		}
		if row["id"] == payID {
			foundStaff = true
		}
	}
	if !foundStaff {
		t.Fatalf("penyewa list missing staff-recorded own-invoice payment %s (items=%v)", payID, items)
	}
	_ = strings.Contains
}

func TestPayments_StaffRecordFullPaymentDedupeRetry(t *testing.T) {
	h := setup(t)
	invoiceID, _ := seedInvoiceSQL(t, h, h.schemaA, tenantA, 1000000)
	body := fmt.Sprintf(`{"invoice_id":%q,"amount_idr":1000000,"method":"cash","idempotency_key":"full-1"}`, invoiceID)
	code, pay, raw := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA, body: body})
	if code != http.StatusCreated {
		t.Fatalf("full record code=%d body=%s", code, raw)
	}
	payID := pay["id"]
	// Retry of the FULL payment must dedupe (200), not 400 exceeds.
	code, pay2, raw := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA, body: body})
	if code != http.StatusOK || pay2["id"] != payID {
		t.Fatalf("full retry code=%d body=%s want 200 same id", code, raw)
	}
	if got := invoicePaid(t, h, h.schemaA, invoiceID); got != 1000000 {
		t.Fatalf("paid=%d want 1000000 (once)", got)
	}
}

// Every money write must carry an idempotency key (matches the agent
// tool): a missing or malformed key is a 400 before any money moves,
// with a stable code the frontend can map.
func TestPayments_IdempotencyKeyRequiredAndValidated(t *testing.T) {
	fake := newFakeStorage()
	proofStorageOverride = fake
	t.Cleanup(func() { proofStorageOverride = nil })
	h := setup(t)
	invoiceID, _ := seedInvoiceSQL(t, h, h.schemaA, tenantA, 1000000)
	_, doc, _ := uploadProof(t, h, h.tokTenantA, invoiceID, jpegBytes, "b.jpg", "image/jpeg")
	docID, _ := doc["id"].(string)

	// Missing key on staff record -> 400 idempotency_required.
	code, body, raw := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":100000,"method":"cash"}`, invoiceID)})
	if code != http.StatusBadRequest || body["code"] != "idempotency_required" {
		t.Fatalf("missing staff key code=%d body=%s", code, raw)
	}
	// Over-long key (>128) -> 400 idempotency_invalid.
	code, body, raw = doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":100000,"method":"cash","idempotency_key":%q}`, invoiceID, strings.Repeat("k", 129))})
	if code != http.StatusBadRequest || body["code"] != "idempotency_invalid" {
		t.Fatalf("invalid staff key code=%d body=%s", code, raw)
	}
	// Any 1..128 char key is accepted (length-only, matching the agent
	// tool) so previously stored keys stay replayable.
	code, body, raw = doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":100000,"method":"cash","idempotency_key":"retry.2026:key 1"}`, invoiceID)})
	if code != http.StatusCreated {
		t.Fatalf("punctuation key code=%d body=%s want 201", code, raw)
	}
	// Missing key on claim -> 400 idempotency_required, even with proof.
	code, body, raw = doReq(t, h.router, "POST", "/payments/claims", reqOpts{session: h.tokTenantA,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":100000,"method":"qris","proof_document_id":%q}`, invoiceID, docID)})
	if code != http.StatusBadRequest || body["code"] != "idempotency_required" {
		t.Fatalf("missing claim key code=%d body=%s", code, raw)
	}
	if got := invoicePaid(t, h, h.schemaA, invoiceID); got != 100000 {
		t.Fatalf("paid=%d want 100000 (only the accepted keyed payment)", got)
	}
}

// ?from/?to are inclusive WIB calendar days over created_at; invalid
// calendar dates answer 400 with a stable code instead of matching
// nothing or 500ing.
func TestPayments_ListDateRangeFilters(t *testing.T) {
	h := setup(t)
	invoiceID, _ := seedInvoiceSQL(t, h, h.schemaA, tenantA, 1000000)
	code, _, raw := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":200000,"method":"cash","idempotency_key":"range-1"}`, invoiceID)})
	if code != http.StatusCreated {
		t.Fatalf("seed payment code=%d body=%s", code, raw)
	}
	today := time.Now().In(wibLoc).Format("2006-01-02")
	tomorrow := time.Now().In(wibLoc).AddDate(0, 0, 1).Format("2006-01-02")

	code, m, raw := doReq(t, h.router, "GET", "/payments/?from="+today+"&to="+today, reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("today range code=%d total=%v body=%s want 1", code, m["total"], raw)
	}
	if hm, ok := m["has_more"].(bool); !ok || hm {
		t.Fatalf("has_more=%v want false present", m["has_more"])
	}
	code, m, raw = doReq(t, h.router, "GET", "/payments/?from="+tomorrow, reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(0) {
		t.Fatalf("tomorrow range code=%d total=%v body=%s want 0", code, m["total"], raw)
	}
	code, m, raw = doReq(t, h.router, "GET", "/payments/?to="+today+"&from="+tomorrow, reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(0) {
		t.Fatalf("empty range code=%d total=%v body=%s want 0", code, m["total"], raw)
	}
	code, m, raw = doReq(t, h.router, "GET", "/payments/?from=2026-02-31", reqOpts{session: h.tokStaffA})
	if code != http.StatusBadRequest || m["code"] != "invalid_from_date" {
		t.Fatalf("bad from date code=%d body=%s", code, raw)
	}
	code, m, raw = doReq(t, h.router, "GET", "/payments/?to=kemarin", reqOpts{session: h.tokStaffA})
	if code != http.StatusBadRequest || m["code"] != "invalid_to_date" {
		t.Fatalf("bad to date code=%d body=%s", code, raw)
	}
}

// A desk proof uploaded by staff A with no invoice_id is owned by A
// but may be attached by ANY active staff/owner of the same tenant
// (shift hand-off); a foreign tenant's staff is still refused.
func TestPayments_StaffDeskProofHandoff(t *testing.T) {
	fake := newFakeStorage()
	proofStorageOverride = fake
	t.Cleanup(func() { proofStorageOverride = nil })
	h := setup(t)
	invoiceID, _ := seedInvoiceSQL(t, h, h.schemaA, tenantA, 1000000)

	code, doc, raw := uploadProof(t, h, h.tokStaffA, "", jpegBytes, "desk.jpg", "image/jpeg")
	if code != http.StatusCreated {
		t.Fatalf("desk upload code=%d body=%s", code, raw)
	}
	docID, _ := doc["id"].(string)
	// Owner A (different staff member) records the payment with that proof.
	code, pay, raw := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokOwnerA,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":300000,"method":"cash","idempotency_key":"handoff-1","proof_document_id":%q}`, invoiceID, docID)})
	if code != http.StatusCreated || pay["proof_document_id"] != docID {
		t.Fatalf("owner attaches desk proof code=%d body=%s", code, raw)
	}
	// Cross-tenant staff B still cannot attach tenant A's document.
	if _, err := h.admin.Exec(context.Background(), fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, role, full_name, is_active)
		 VALUES ($1,'tenant@a.test','penyewa','Tenant B',true)
		 ON CONFLICT (tenant_id, email) DO NOTHING`,
		testutil.Table(h.schemaB, "dblessing_users")), tenantB); err != nil {
		t.Fatal(err)
	}
	invoiceB, _ := seedInvoiceSQL(t, h, h.schemaB, tenantB, 1000000)
	code, m, raw := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokOwnerB,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":100000,"method":"cash","idempotency_key":"handoff-2","proof_document_id":%q}`, invoiceB, docID)})
	if code != http.StatusBadRequest || m["code"] != "invalid_proof" {
		t.Fatalf("cross-tenant proof attach code=%d body=%s want 400 invalid_proof", code, raw)
	}
}

func TestPayments_NegativeRoleAndClientTokenGates(t *testing.T) {
	fake := newFakeStorage()
	proofStorageOverride = fake
	t.Cleanup(func() { proofStorageOverride = nil })
	h := setup(t)
	invoiceID, _ := seedInvoiceSQL(t, h, h.schemaA, tenantA, 1500000)

	// Seed one confirmed payment (void target) and one pending claim
	// (approve/decline target).
	code, pay, raw := doReq(t, h.router, "POST", "/payments/staff", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":500000,"method":"cash","idempotency_key":"neg-confirm-1"}`, invoiceID)})
	if code != http.StatusCreated {
		t.Fatalf("seed confirmed code=%d body=%s", code, raw)
	}
	confirmedID, _ := pay["id"].(string)

	code, doc, raw := uploadProof(t, h, h.tokTenantA, invoiceID, jpegBytes, "b.jpg", "image/jpeg")
	if code != http.StatusCreated {
		t.Fatalf("upload proof code=%d body=%s", code, raw)
	}
	docID, _ := doc["id"].(string)
	code, pay, raw = doReq(t, h.router, "POST", "/payments/claims", reqOpts{session: h.tokTenantA,
		body: fmt.Sprintf(`{"invoice_id":%q,"amount_idr":300000,"method":"transfer","proof_document_id":%q,"idempotency_key":"neg-pending-1"}`, invoiceID, docID)})
	if code != http.StatusCreated {
		t.Fatalf("seed pending code=%d body=%s", code, raw)
	}
	pendingID, _ := pay["id"].(string)

	checkForbidden := func(name, method, path string, o reqOpts) {
		t.Helper()
		code, m, raw := doReq(t, h.router, method, path, o)
		if code != http.StatusForbidden {
			t.Fatalf("%s code=%d body=%s want 403", name, code, raw)
		}
		if c, _ := m["code"].(string); c == "" {
			t.Fatalf("%s missing error code body=%s", name, raw)
		}
	}

	// Pegawai cannot void a confirmed payment (owner+step-up only).
	checkForbidden("pegawai void", "POST", "/payments/"+confirmedID+"/void",
		reqOpts{session: h.tokStaffA, body: `{"reason":"salah catat"}`})
	// Penyewa cannot approve or decline claims.
	checkForbidden("penyewa approve", "POST", "/payments/"+pendingID+"/approve",
		reqOpts{session: h.tokTenantA})
	checkForbidden("penyewa decline", "POST", "/payments/"+pendingID+"/decline",
		reqOpts{session: h.tokTenantA, body: `{"reason":"tidak valid"}`})
	// Client tokens cannot approve or void either.
	checkForbidden("client approve", "POST", "/payments/"+pendingID+"/approve",
		reqOpts{client: "tok-dbpay-a"})
	checkForbidden("client void", "POST", "/payments/"+confirmedID+"/void",
		reqOpts{client: "tok-dbpay-a", body: `{"reason":"salah catat"}`})
}
