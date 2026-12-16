package moves

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

// seedMoveWorld builds: typeA(1.5jt) room101 occupied by seeded
// penyewa lease (deposit 2jt collected), typeB(1.8jt) room201 vacant.
func seedMoveWorld(t *testing.T, h *harness) (leaseID, room101, room201, penyewaID string) {
	t.Helper()
	ctx := context.Background()
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email='tenant@a.test'`,
		testutil.Table(h.schemaA, "dblessing_users"))).Scan(&penyewaID); err != nil {
		t.Fatal(err)
	}
	mkType := func(name string, price int64) string {
		var id string
		if err := h.admin.QueryRow(ctx, fmt.Sprintf(
			`INSERT INTO %s (tenant_id, name, base_price_idr) VALUES ($1,$2,$3) RETURNING id::text`,
			testutil.Table(h.schemaA, "dblessing_room_types")), tenantA, name, price).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	mkRoom := func(typeID string, floor int, number, status string) string {
		var id string
		if err := h.admin.QueryRow(ctx, fmt.Sprintf(
			`INSERT INTO %s (tenant_id, room_type_id, floor, room_number, status)
			 VALUES ($1,$2::uuid,$3,$4,$5) RETURNING id::text`,
			testutil.Table(h.schemaA, "dblessing_rooms")), tenantA, typeID, floor, number, status).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	typeA := mkType("Tipe A", 1500000)
	typeB := mkType("Tipe B", 1800000)
	room101 = mkRoom(typeA, 1, "101", "occupied")
	room201 = mkRoom(typeB, 2, "201", "vacant")
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, user_id, room_id, start_date, monthly_rent_idr, deposit_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'2026-12-01'::date,1500000,2000000,'active') RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_leases")), tenantA, penyewaID, room101).Scan(&leaseID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, kind, amount_idr, recorded_by)
		 VALUES ($1,$2::uuid,$3::uuid,'collected',2000000,'seed')`,
		testutil.Table(h.schemaA, "dblessing_deposit_movements")), tenantA, leaseID, penyewaID); err != nil {
		t.Fatal(err)
	}
	return leaseID, room101, room201, penyewaID
}

func TestMoves_RequestApproveExecutes(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	leaseID, room101, room201, _ := seedMoveWorld(t, h)

	code, m, raw := doReq(t, h.router, "POST", "/moves/", reqOpts{session: h.tokTenantA,
		body: fmt.Sprintf(`{"to_room_id":%q,"requested_start":"2027-01-01","reason":"butuh lebih tenang"}`, room201)})
	if code != http.StatusCreated {
		t.Fatalf("request move code=%d body=%s", code, raw)
	}
	moveID, _ := m["id"].(string)
	if m["price_diff_idr"] != float64(300000) || m["from_label"] != "Lt.1 · 101" || m["to_label"] != "Lt.2 · 201" {
		t.Fatalf("move=%v", m)
	}

	code, m, raw = doReq(t, h.router, "POST", "/moves/"+moveID+"/approve", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["status"] != "executed" {
		t.Fatalf("approve code=%d body=%s", code, raw)
	}
	newLeaseID, _ := m["resulting_lease_id"].(string)
	if newLeaseID == "" || newLeaseID == leaseID {
		t.Fatalf("resulting lease=%v", m["resulting_lease_id"])
	}
	// Old lease ended day before new start; new lease snapshots price + deposit.
	var oldStatus, oldEnd string
	var newRent, newDeposit int64
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT status, end_date::text FROM %s WHERE id=$1::uuid`,
		testutil.Table(h.schemaA, "dblessing_leases")), leaseID).Scan(&oldStatus, &oldEnd); err != nil {
		t.Fatal(err)
	}
	if oldStatus != "ended" || oldEnd != "2026-12-31" {
		t.Fatalf("old lease status=%q end=%q want ended/2026-12-31", oldStatus, oldEnd)
	}
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT monthly_rent_idr, deposit_idr FROM %s WHERE id=$1::uuid`,
		testutil.Table(h.schemaA, "dblessing_leases")), newLeaseID).Scan(&newRent, &newDeposit); err != nil {
		t.Fatal(err)
	}
	if newRent != 1800000 || newDeposit != 2000000 {
		t.Fatalf("new lease rent=%d deposit=%d want 1800000/2000000", newRent, newDeposit)
	}
	// Rooms flipped.
	statusOf := func(roomID string) string {
		var s string
		if err := h.admin.QueryRow(ctx, fmt.Sprintf(
			`SELECT status FROM %s WHERE id=$1::uuid`,
			testutil.Table(h.schemaA, "dblessing_rooms")), roomID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if statusOf(room101) != "vacant" || statusOf(room201) != "occupied" {
		t.Fatalf("rooms from=%q to=%q want vacant/occupied", statusOf(room101), statusOf(room201))
	}
	// Deposit carry pair exists.
	var pair int
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE (lease_id=$1::uuid AND kind='applied') OR (lease_id=$2::uuid AND kind='collected')`,
		testutil.Table(h.schemaA, "dblessing_deposit_movements")), leaseID, newLeaseID).Scan(&pair); err != nil {
		t.Fatal(err)
	}
	if pair != 2 {
		t.Fatalf("deposit carry movements=%d want 2", pair)
	}
	// Double approve -> 409.
	code, _, _ = doReq(t, h.router, "POST", "/moves/"+moveID+"/approve", reqOpts{session: h.tokStaffA})
	if code != http.StatusConflict {
		t.Fatalf("double approve code=%d want 409", code)
	}
}

func TestMoves_RejectCancelAndGuards(t *testing.T) {
	h := setup(t)
	_, room101, room201, penyewaID := seedMoveWorld(t, h)
	_ = room101

	// Target occupied (own current room is occupied) -> 409 via self-room check is 400;
	// use another tenant's vacant? Simply: request move to own current room -> 400.
	code, _, _ := doReq(t, h.router, "POST", "/moves/", reqOpts{session: h.tokTenantA,
		body: fmt.Sprintf(`{"to_room_id":%q,"requested_start":"2027-01-01"}`, room101)})
	if code != http.StatusBadRequest {
		t.Fatalf("move to own room code=%d want 400", code)
	}
	// Request valid move, then staff rejects with reason.
	code, m, raw := doReq(t, h.router, "POST", "/moves/", reqOpts{session: h.tokTenantA,
		body: fmt.Sprintf(`{"to_room_id":%q,"requested_start":"2027-02-01"}`, room201)})
	if code != http.StatusCreated {
		t.Fatalf("request code=%d body=%s", code, raw)
	}
	moveID, _ := m["id"].(string)
	code, m, raw = doReq(t, h.router, "POST", "/moves/"+moveID+"/reject", reqOpts{session: h.tokStaffA,
		body: `{"reason":"kamar sedang renovasi"}`})
	if code != http.StatusOK || m["status"] != "rejected" || m["decision_note"] != "kamar sedang renovasi" {
		t.Fatalf("reject code=%d body=%s", code, raw)
	}
	// Cancel path: new request then penyewa cancels own.
	code, m, raw = doReq(t, h.router, "POST", "/moves/", reqOpts{session: h.tokTenantA,
		body: fmt.Sprintf(`{"to_room_id":%q,"requested_start":"2027-03-01"}`, room201)})
	if code != http.StatusCreated {
		t.Fatalf("request2 code=%d body=%s", code, raw)
	}
	move2, _ := m["id"].(string)
	code, m, raw = doReq(t, h.router, "POST", "/moves/"+move2+"/cancel", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["status"] != "cancelled" {
		t.Fatalf("cancel code=%d body=%s", code, raw)
	}
	// Staff session cannot create moves (penyewa-only endpoint).
	code, _, _ = doReq(t, h.router, "POST", "/moves/", reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"to_room_id":%q,"requested_start":"2027-01-01"}`, room201)})
	if code != http.StatusForbidden {
		t.Fatalf("staff create move code=%d want 403", code)
	}
	_ = penyewaID
	// List: penyewa sees own moves (3 created: rejected + cancelled + ... own room attempt failed).
	code, m, _ = doReq(t, h.router, "GET", "/moves/", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["total"] != float64(2) {
		t.Fatalf("penyewa moves total=%v want 2", m["total"])
	}
}

func TestMoves_VacantUnitsForPenyewa(t *testing.T) {
	h := setup(t)
	seedMoveWorld(t, h)
	code, m, raw := doReq(t, h.router, "GET", "/moves/vacant-units", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK {
		t.Fatalf("vacant units code=%d body=%s", code, raw)
	}
	items, _ := m["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items=%d want 1 (only room 201 vacant)", len(items))
	}
	first, _ := items[0].(map[string]any)
	if first["room_label"] != "Lt.2 · 201" || first["base_price_idr"] != float64(1800000) {
		t.Fatalf("vacant unit=%v", first)
	}
	// Staff cannot use the penyewa projection endpoint.
	code, _, _ = doReq(t, h.router, "GET", "/moves/vacant-units", reqOpts{session: h.tokStaffA})
	if code != http.StatusForbidden {
		t.Fatalf("staff vacant units code=%d want 403", code)
	}
}

func TestMoves_NegativeRoleGates(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	_, _, room201, _ := seedMoveWorld(t, h)

	code, m, raw := doReq(t, h.router, "POST", "/moves/", reqOpts{session: h.tokTenantA,
		body: fmt.Sprintf(`{"to_room_id":%q,"requested_start":"2027-01-01","reason":"pindah"}`, room201)})
	if code != http.StatusCreated {
		t.Fatalf("request move code=%d body=%s", code, raw)
	}
	moveID, _ := m["id"].(string)

	// Staff-only decisions refuse a penyewa session.
	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"penyewa approve", "/moves/" + moveID + "/approve", ""},
		{"penyewa reject", "/moves/" + moveID + "/reject", `{"reason":"tidak setuju"}`},
	} {
		code, m, raw := doReq(t, h.router, "POST", tc.path, reqOpts{session: h.tokTenantA, body: tc.body})
		if code != http.StatusForbidden {
			t.Fatalf("%s code=%d body=%s want 403", tc.name, code, raw)
		}
		if c, _ := m["code"].(string); c == "" {
			t.Fatalf("%s missing error code body=%s", tc.name, raw)
		}
	}

	// A foreign penyewa cannot cancel someone else's move.
	foreignTok := h.tokTenantA + "-foreign"
	testutil.SeedStaffSession(t, ctx, h.admin, h.schemaA, tenantA, "tenant2@a.test", "penyewa", foreignTok)
	code, m, raw = doReq(t, h.router, "POST", "/moves/"+moveID+"/cancel", reqOpts{session: foreignTok})
	if code != http.StatusNotFound {
		t.Fatalf("foreign penyewa cancel code=%d body=%s want 404", code, raw)
	}
	if c, _ := m["code"].(string); c == "" {
		t.Fatalf("foreign penyewa cancel missing error code body=%s", raw)
	}
}
