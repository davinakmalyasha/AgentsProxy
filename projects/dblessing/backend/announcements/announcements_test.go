package announcements

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

// seedPenyewaLeaseFloor gives the seeded penyewa an active lease on floor 1.
func seedPenyewaLeaseFloor(t *testing.T, h *harness, schema, tenant string, floor int) {
	t.Helper()
	ctx := context.Background()
	var userID, typeID, roomID string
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
		 VALUES ($1,$2::uuid,$3,'101','occupied') RETURNING id::text`,
		testutil.Table(schema, "dblessing_rooms")), tenant, typeID, floor).Scan(&roomID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, user_id, room_id, start_date, monthly_rent_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'2026-12-01'::date,1000000,'active')`,
		testutil.Table(schema, "dblessing_leases")), tenant, userID, roomID); err != nil {
		t.Fatal(err)
	}
}

func TestAnnouncements_VisibilityRules(t *testing.T) {
	h := setup(t)
	seedPenyewaLeaseFloor(t, h, h.schemaA, tenantA, 1)

	create := func(body string) (int, map[string]any) {
		code, m, _ := doReq(t, h.router, "POST", "/announcements/", reqOpts{session: h.tokStaffA, body: body})
		return code, m
	}
	code, all := create(`{"title":"Umum","body":"semua penghuni"}`)
	if code != http.StatusCreated {
		t.Fatalf("create all code=%d", code)
	}
	code, floor1 := create(`{"title":"Lt1 saja","body":"lantai satu","audience":"floor","floor":1}`)
	if code != http.StatusCreated {
		t.Fatalf("create floor1 code=%d", code)
	}
	code, floor2 := create(`{"title":"Lt2 saja","body":"lantai dua","audience":"floor","floor":2}`)
	if code != http.StatusCreated {
		t.Fatalf("create floor2 code=%d", code)
	}
	// Already-expired (but otherwise valid: expires after publish)
	// post: staff still sees it, penyewa does not.
	code, _ = create(`{"title":"Kedaluwarsa","body":"lama","published_at":"2020-01-01T00:00:00Z","expires_at":"2020-06-01T00:00:00Z"}`)
	if code != http.StatusCreated {
		t.Fatalf("create expired code=%d", code)
	}

	// Penyewa (floor 1 lease) sees Umum + Lt1 only (2), pinned order irrelevant.
	code, m, raw := doReq(t, h.router, "GET", "/announcements/", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["total"] != float64(2) {
		t.Fatalf("penyewa list code=%d total=%v body=%s", code, m["total"], raw)
	}
	// Staff sees all 4.
	code, m, _ = doReq(t, h.router, "GET", "/announcements/", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(4) {
		t.Fatalf("staff list code=%d total=%v want 4", code, m["total"])
	}
	// Penyewa direct GET of floor-2 post -> 404.
	code, _, _ = doReq(t, h.router, "GET", "/announcements/"+floor2["id"].(string), reqOpts{session: h.tokTenantA})
	if code != http.StatusNotFound {
		t.Fatalf("penyewa floor2 get code=%d want 404", code)
	}
	code, _, _ = doReq(t, h.router, "GET", "/announcements/"+all["id"].(string), reqOpts{session: h.tokTenantA})
	if code != http.StatusOK {
		t.Fatalf("penyewa all get code=%d want 200", code)
	}
	_ = floor1
	// Penyewa cannot create.
	code, _, _ = doReq(t, h.router, "POST", "/announcements/", reqOpts{session: h.tokTenantA,
		body: `{"title":"x"}`})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa create code=%d want 403", code)
	}
	// Floor audience without floor -> 400.
	code, _, _ = doReq(t, h.router, "POST", "/announcements/", reqOpts{session: h.tokStaffA,
		body: `{"title":"x","audience":"floor"}`})
	if code != http.StatusBadRequest {
		t.Fatalf("floor without number code=%d want 400", code)
	}
	// expires_at must be after published_at (was silently invisible).
	code, _ = create(`{"title":"x","published_at":"2026-01-02T00:00:00Z","expires_at":"2026-01-01T00:00:00Z"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("expires before published code=%d want 400", code)
	}
	// Staff patch works and is visible; penyewa patch is staff-only.
	code, m, _ = doReq(t, h.router, "PATCH", "/announcements/"+floor2["id"].(string), reqOpts{
		session: h.tokStaffA, body: `{"title":"Lt2 revisi"}`})
	if code != http.StatusOK || m["title"] != "Lt2 revisi" {
		t.Fatalf("staff patch code=%d body=%v", code, m)
	}
	code, _, _ = doReq(t, h.router, "PATCH", "/announcements/"+floor2["id"].(string), reqOpts{
		session: h.tokTenantA, body: `{"title":"hack"}`})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa patch code=%d want 403", code)
	}
	// Patching expiry to before the publish time is refused too.
	code, _, _ = doReq(t, h.router, "PATCH", "/announcements/"+all["id"].(string), reqOpts{
		session: h.tokStaffA, body: `{"expires_at":"2020-01-01T00:00:00Z"}`})
	if code != http.StatusBadRequest {
		t.Fatalf("patch expires<=published code=%d want 400", code)
	}
	// Staff delete soft-deletes; the row leaves even the staff list.
	code, _, _ = doReq(t, h.router, "DELETE", "/announcements/"+floor1["id"].(string), reqOpts{session: h.tokStaffA})
	if code != http.StatusOK {
		t.Fatalf("staff delete code=%d want 200", code)
	}
	code, m, _ = doReq(t, h.router, "GET", "/announcements/", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(3) {
		t.Fatalf("staff list after delete total=%v want 3", m["total"])
	}
}
