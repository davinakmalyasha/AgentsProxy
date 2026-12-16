package tenants

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

func seedTypeAndRoom(t *testing.T, h *harness, schema, tenant string, floor int, number string, price int64) (roomID string) {
	t.Helper()
	ctx := context.Background()
	var typeID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, name, base_price_idr) VALUES ($1,'Tipe A',$2) RETURNING id::text`,
		testutil.Table(schema, "dblessing_room_types")), tenant, price).Scan(&typeID); err != nil {
		t.Fatal(err)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, room_type_id, floor, room_number, status)
		 VALUES ($1,$2::uuid,$3,$4,'vacant') RETURNING id::text`,
		testutil.Table(schema, "dblessing_rooms")), tenant, typeID, floor, number).Scan(&roomID); err != nil {
		t.Fatal(err)
	}
	return roomID
}

func userIDByEmail(t *testing.T, h *harness, schema, email string) string {
	t.Helper()
	var id string
	if err := h.admin.QueryRow(context.Background(), fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email=$1`,
		testutil.Table(schema, "dblessing_users")), email).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTenants_CreateLeaseLifecycle(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	roomID := seedTypeAndRoom(t, h, h.schemaA, tenantA, 1, "101", 1500000)
	penyewaID := userIDByEmail(t, h, h.schemaA, "tenant@a.test")

	code, m, raw := doReq(t, h.router, "POST", "/tenants/leases", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"user_id":%q,"room_id":%q,"start_date":"2026-12-01","deposit_idr":2000000}`, penyewaID, roomID)})
	if code != http.StatusCreated {
		t.Fatalf("create lease code=%d body=%s", code, raw)
	}
	if m["monthly_rent_idr"] != float64(1500000) || m["room_label"] != "Lt.1 · 101" {
		t.Fatalf("lease=%v", m)
	}
	leaseID, _ := m["id"].(string)

	var roomStatus string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT status FROM %s WHERE id=$1::uuid`,
		testutil.Table(h.schemaA, "dblessing_rooms")), roomID).Scan(&roomStatus); err != nil {
		t.Fatal(err)
	}
	if roomStatus != "occupied" {
		t.Fatalf("room status=%q want occupied", roomStatus)
	}
	var movements int
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE lease_id=$1::uuid AND kind='collected' AND amount_idr=2000000`,
		testutil.Table(h.schemaA, "dblessing_deposit_movements")), leaseID).Scan(&movements); err != nil {
		t.Fatal(err)
	}
	if movements != 1 {
		t.Fatalf("deposit movements=%d want 1", movements)
	}

	// Second active lease for the same user (different room) -> 409.
	otherRoom := seedTypeAndRoom(t, h, h.schemaA, tenantA, 1, "102", 1500000)
	code, _, _ = doReq(t, h.router, "POST", "/tenants/leases", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"user_id":%q,"room_id":%q,"start_date":"2026-12-01"}`, penyewaID, otherRoom)})
	if code != http.StatusConflict {
		t.Fatalf("second lease same user code=%d want 409", code)
	}

	// Deposit refund is money out: owner-only. Staff gets 403.
	code, _, _ = doReq(t, h.router, "PATCH", "/tenants/leases/"+leaseID, reqOpts{session: h.tokStaffA,
		body: `{"status":"ended","end_date":"2026-12-31","deposit_refund_idr":2000000}`})
	if code != http.StatusForbidden {
		t.Fatalf("staff deposit refund code=%d want 403", code)
	}
	// A refund without a closing status is refused outright (it
	// would otherwise be silently dropped), even for the owner.
	code, _, _ = doReq(t, h.router, "PATCH", "/tenants/leases/"+leaseID, reqOpts{session: h.tokOwnerA,
		body: `{"deposit_refund_idr":2000000}`})
	if code != http.StatusBadRequest {
		t.Fatalf("refund without closing code=%d want 400", code)
	}
	// End the lease with deposit refund (owner).
	code, m, raw = doReq(t, h.router, "PATCH", "/tenants/leases/"+leaseID, reqOpts{session: h.tokOwnerA,
		body: `{"status":"ended","end_date":"2026-12-31","deposit_refund_idr":2000000}`})
	if code != http.StatusOK || m["status"] != "ended" {
		t.Fatalf("end lease code=%d body=%s", code, raw)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT status FROM %s WHERE id=$1::uuid`,
		testutil.Table(h.schemaA, "dblessing_rooms")), roomID).Scan(&roomStatus); err != nil {
		t.Fatal(err)
	}
	if roomStatus != "vacant" {
		t.Fatalf("room after end=%q want vacant", roomStatus)
	}
	var refunds int
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE lease_id=$1::uuid AND kind='refunded'`,
		testutil.Table(h.schemaA, "dblessing_deposit_movements")), leaseID).Scan(&refunds); err != nil {
		t.Fatal(err)
	}
	if refunds != 1 {
		t.Fatalf("refund movements=%d want 1", refunds)
	}
	// Ended lease cannot end again.
	code, _, _ = doReq(t, h.router, "PATCH", "/tenants/leases/"+leaseID, reqOpts{session: h.tokStaffA,
		body: `{"status":"ended"}`})
	if code != http.StatusConflict {
		t.Fatalf("re-end code=%d want 409", code)
	}
}

func TestTenants_CreateLeaseGuards(t *testing.T) {
	h := setup(t)
	roomID := seedTypeAndRoom(t, h, h.schemaA, tenantA, 2, "201", 1000000)
	staffID := userIDByEmail(t, h, h.schemaA, "staff@a.test")
	penyewaID := userIDByEmail(t, h, h.schemaA, "tenant@a.test")

	code, _, _ := doReq(t, h.router, "POST", "/tenants/leases", reqOpts{session: h.tokOwnerA,
		body: fmt.Sprintf(`{"user_id":%q,"room_id":%q,"start_date":"2026-12-01"}`, staffID, roomID)})
	if code != http.StatusBadRequest {
		t.Fatalf("staff as penyewa code=%d want 400", code)
	}
	code, _, _ = doReq(t, h.router, "POST", "/tenants/leases", reqOpts{session: h.tokOwnerA,
		body: fmt.Sprintf(`{"user_id":"00000000-0000-0000-0000-000000000999","room_id":%q,"start_date":"2026-12-01"}`, roomID)})
	if code != http.StatusBadRequest {
		t.Fatalf("unknown user code=%d want 400", code)
	}
	code, _, _ = doReq(t, h.router, "POST", "/tenants/leases", reqOpts{session: h.tokOwnerA,
		body: fmt.Sprintf(`{"user_id":%q,"room_id":"00000000-0000-0000-0000-000000000999","start_date":"2026-12-01"}`, penyewaID)})
	if code != http.StatusBadRequest {
		t.Fatalf("unknown room code=%d want 400", code)
	}
	code, _, _ = doReq(t, h.router, "POST", "/tenants/leases", reqOpts{session: h.tokTenantA,
		body: fmt.Sprintf(`{"user_id":%q,"room_id":%q,"start_date":"2026-12-01"}`, penyewaID, roomID)})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa create lease code=%d want 403", code)
	}
	code, _, _ = doReq(t, h.router, "POST", "/tenants/leases", reqOpts{session: h.tokOwnerA,
		body: fmt.Sprintf(`{"user_id":%q,"room_id":%q,"start_date":"2026-13-40"}`, penyewaID, roomID)})
	if code != http.StatusBadRequest {
		t.Fatalf("bad date code=%d want 400", code)
	}
}

func TestTenants_DirectoryAndProfileMasking(t *testing.T) {
	h := setup(t)
	roomID := seedTypeAndRoom(t, h, h.schemaA, tenantA, 1, "101", 1500000)
	penyewaID := userIDByEmail(t, h, h.schemaA, "tenant@a.test")
	code, _, raw := doReq(t, h.router, "POST", "/tenants/leases", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"user_id":%q,"room_id":%q,"start_date":"2026-12-01"}`, penyewaID, roomID)})
	if code != http.StatusCreated {
		t.Fatalf("lease code=%d body=%s", code, raw)
	}

	code, m, raw := doReq(t, h.router, "GET", "/tenants/directory", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK {
		t.Fatalf("directory code=%d body=%s", code, raw)
	}
	items, _ := m["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("directory items=%d want 1", len(items))
	}
	first, _ := items[0].(map[string]any)
	if first["room_label"] != "Lt.1 · 101" {
		t.Fatalf("directory label=%v", first["room_label"])
	}

	code, _, raw = doReq(t, h.router, "PATCH", "/tenants/profiles/"+penyewaID, reqOpts{session: h.tokStaffA,
		body: `{"emergency_name":"Ibu Budi","emergency_phone":"0812000","ktp_number":"3171011234567890"}`})
	if code != http.StatusOK {
		t.Fatalf("patch profile code=%d body=%s", code, raw)
	}
	code, m, raw = doReq(t, h.router, "GET", "/tenants/profiles/"+penyewaID, reqOpts{session: h.tokStaffA})
	if code != http.StatusOK {
		t.Fatalf("get profile code=%d body=%s", code, raw)
	}
	if m["ktp_last4"] != "7890" {
		t.Fatalf("ktp_last4=%v want 7890", m["ktp_last4"])
	}
	if strings.Contains(raw, "3171011234567890") {
		t.Fatalf("full KTP leaked in response: %s", raw)
	}
	code, _, _ = doReq(t, h.router, "GET", "/tenants/profiles/"+penyewaID, reqOpts{session: h.tokTenantA})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa profile read code=%d want 403", code)
	}
	code, m, _ = doReq(t, h.router, "GET", "/tenants/directory", reqOpts{session: h.tokOwnerB})
	if code != http.StatusOK || m["total"] != float64(0) {
		t.Fatalf("B directory code=%d total=%v want 0", code, m["total"])
	}
}

func TestTenants_MyLeaseEndpoint(t *testing.T) {
	h := setup(t)
	roomID := seedTypeAndRoom(t, h, h.schemaA, tenantA, 1, "101", 1500000)
	penyewaID := userIDByEmail(t, h, h.schemaA, "tenant@a.test")

	// No lease yet: 200 with lease=null (honest empty state).
	code, m, raw := doReq(t, h.router, "GET", "/tenants/leases/mine", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["lease"] != nil {
		t.Fatalf("empty mine code=%d body=%s", code, raw)
	}
	code, _, raw = doReq(t, h.router, "POST", "/tenants/leases", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"user_id":%q,"room_id":%q,"start_date":"2026-12-01"}`, penyewaID, roomID)})
	if code != http.StatusCreated {
		t.Fatalf("create lease code=%d body=%s", code, raw)
	}
	code, m, raw = doReq(t, h.router, "GET", "/tenants/leases/mine", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK {
		t.Fatalf("mine code=%d body=%s", code, raw)
	}
	lease, _ := m["lease"].(map[string]any)
	if lease == nil || lease["room_label"] != "Lt.1 · 101" {
		t.Fatalf("mine lease=%v", m["lease"])
	}
	// Staff role cannot use the penyewa projection.
	code, _, _ = doReq(t, h.router, "GET", "/tenants/leases/mine", reqOpts{session: h.tokStaffA})
	if code != http.StatusForbidden {
		t.Fatalf("staff mine code=%d want 403", code)
	}
}

func TestTenants_NegativeRoleGates(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	roomID := seedTypeAndRoom(t, h, h.schemaA, tenantA, 1, "101", 1500000)
	penyewaID := userIDByEmail(t, h, h.schemaA, "tenant@a.test")

	// Seed a second penyewa with their own lease in tenant A.
	otherTok := h.tokTenantA + "-other"
	testutil.SeedStaffSession(t, ctx, h.admin, h.schemaA, tenantA, "tenant2@a.test", "penyewa", otherTok)
	otherID := userIDByEmail(t, h, h.schemaA, "tenant2@a.test")
	code, m, raw := doReq(t, h.router, "POST", "/tenants/leases", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"user_id":%q,"room_id":%q,"start_date":"2026-12-01"}`, otherID, roomID)})
	if code != http.StatusCreated {
		t.Fatalf("create other lease code=%d body=%s", code, raw)
	}
	otherLeaseID, _ := m["id"].(string)

	// Penyewa cannot list the staff lease registry.
	code, m, raw = doReq(t, h.router, "GET", "/tenants/leases", reqOpts{session: h.tokTenantA})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa list leases code=%d body=%s want 403", code, raw)
	}
	if c, _ := m["code"].(string); c == "" {
		t.Fatalf("penyewa list leases missing error code body=%s", raw)
	}

	// Another penyewa's lease is invisible (404) to the caller.
	code, m, raw = doReq(t, h.router, "GET", "/tenants/leases/"+otherLeaseID, reqOpts{session: h.tokTenantA})
	if code != http.StatusNotFound {
		t.Fatalf("foreign lease get code=%d body=%s want 404", code, raw)
	}
	if c, _ := m["code"].(string); c == "" {
		t.Fatalf("foreign lease get missing error code body=%s", raw)
	}

	// Directory and profile mutation are staff-only.
	code, m, raw = doReq(t, h.router, "GET", "/tenants/directory", reqOpts{session: h.tokTenantA})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa directory code=%d body=%s want 403", code, raw)
	}
	if c, _ := m["code"].(string); c == "" {
		t.Fatalf("penyewa directory missing error code body=%s", raw)
	}

	code, m, raw = doReq(t, h.router, "PATCH", "/tenants/profiles/"+penyewaID, reqOpts{session: h.tokTenantA,
		body: `{"emergency_name":"Sendiri"}`})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa patch profile code=%d body=%s want 403", code, raw)
	}
	if c, _ := m["code"].(string); c == "" {
		t.Fatalf("penyewa patch profile missing error code body=%s", raw)
	}
}
