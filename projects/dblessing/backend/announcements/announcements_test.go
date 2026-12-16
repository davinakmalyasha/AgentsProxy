package announcements

import (
	"context"
	"fmt"
	"net/http"
	"strings"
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

// A live announcement notifies matching active penyewa (inbox row per
// recipient); floor-targeted posts only reach residents on that floor,
// and scheduled/expired notices don't notify at create time.
func TestAnnouncements_LiveCreateNotifiesMatchingResidents(t *testing.T) {
	h := setup(t)
	seedPenyewaLeaseFloor(t, h, h.schemaA, tenantA, 1)
	ctx := context.Background()
	// A second active penyewa WITHOUT a lease: audience=all must reach
	// them too (visibleWhere shows all-audience posts without a lease).
	var unleasedID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, role, full_name, is_active)
		 VALUES ($1,'unleased@a.test','penyewa','Tanpa Sewa',true) RETURNING id::text`,
		testutil.Table(h.schemaA, "dblessing_users")), tenantA).Scan(&unleasedID); err != nil {
		t.Fatal(err)
	}

	notifCount := func(annID string) int {
		t.Helper()
		var n int
		if err := h.admin.QueryRow(ctx, fmt.Sprintf(
			`SELECT COUNT(*) FROM %s WHERE tenant_id=$1 AND kind='announcement' AND dedupe_key=$2`,
			testutil.Table(h.schemaA, "dblessing_notifications")),
			tenantA, "announcement:"+annID+":inbox").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	create := func(body string) string {
		t.Helper()
		code, m, raw := doReq(t, h.router, "POST", "/announcements/", reqOpts{session: h.tokStaffA, body: body})
		if code != http.StatusCreated {
			t.Fatalf("create code=%d body=%s", code, raw)
		}
		return m["id"].(string)
	}

	allID := create(`{"title":"Air mati","body":"Pukul 10-12 WIB perbaikan pipa lantai 1"}`)
	// Both active penyewa: the leased resident AND the unleased account.
	if got := notifCount(allID); got != 2 {
		t.Fatalf("audience=all notifications=%d want 2 (leased + unleased)", got)
	}
	var unleasedNotifs int
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE tenant_id=$1 AND dedupe_key=$2 AND user_id=$3::uuid`,
		testutil.Table(h.schemaA, "dblessing_notifications")),
		tenantA, "announcement:"+allID+":inbox", unleasedID).Scan(&unleasedNotifs); err != nil {
		t.Fatal(err)
	}
	if unleasedNotifs != 1 {
		t.Fatalf("unleased penyewa audience=all notifications=%d want 1", unleasedNotifs)
	}
	// Body excerpt and link point at the tenant announcement page.
	var title, body, link, uid string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT n.title, n.body, n.link, n.user_id::text
		   FROM %s n JOIN %s u ON u.id = n.user_id AND u.tenant_id = n.tenant_id
		  WHERE n.tenant_id=$1 AND n.dedupe_key=$2 AND u.email='tenant@a.test'`,
		testutil.Table(h.schemaA, "dblessing_notifications"),
		testutil.Table(h.schemaA, "dblessing_users")), tenantA, "announcement:"+allID+":inbox").
		Scan(&title, &body, &link, &uid); err != nil {
		t.Fatal(err)
	}
	if title != "Pengumuman: Air mati" || link != "/penghuni/pengumuman" || body == "" {
		t.Fatalf("notification title=%q body=%q link=%q", title, body, link)
	}
	// Floor 2: nobody lives there -> no notification.
	floor2ID := create(`{"title":"Lantai 2","body":"khusus lantai 2","audience":"floor","floor":2}`)
	if got := notifCount(floor2ID); got != 0 {
		t.Fatalf("floor=2 notifications=%d want 0", got)
	}
	// Floor 1 -> only the resident with an active lease on floor 1.
	floor1ID := create(`{"title":"Lantai 1","body":"khusus lantai 1","audience":"floor","floor":1}`)
	if got := notifCount(floor1ID); got != 1 {
		t.Fatalf("floor=1 notifications=%d want 1", got)
	}
	// Scheduled (future) and already-expired notices don't notify.
	futureID := create(`{"title":"Nanti","body":"terjadwal","published_at":"2099-01-01T00:00:00Z"}`)
	if got := notifCount(futureID); got != 0 {
		t.Fatalf("future announcement notifications=%d want 0", got)
	}
	expiredID := create(`{"title":"Lama","body":"kedaluwarsa","published_at":"2020-01-01T00:00:00Z","expires_at":"2020-06-01T00:00:00Z"}`)
	if got := notifCount(expiredID); got != 0 {
		t.Fatalf("expired announcement notifications=%d want 0", got)
	}
	// Only penyewa accounts receive resident announcement rows (never staff/owner).
	var nonResident int
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s n JOIN %s u ON u.id = n.user_id AND u.tenant_id = n.tenant_id
		  WHERE n.tenant_id=$1 AND n.kind='announcement' AND u.role <> 'penyewa'`,
		testutil.Table(h.schemaA, "dblessing_notifications"),
		testutil.Table(h.schemaA, "dblessing_users")), tenantA).Scan(&nonResident); err != nil {
		t.Fatal(err)
	}
	if nonResident != 0 {
		t.Fatalf("unexpected non-resident announcement notifications=%d", nonResident)
	}
	_ = uid
}

// ?q= filters by title/body for staff and penyewa alike (within the
// caller's visibility scope), escapes LIKE wildcards, and caps length.
func TestAnnouncements_SearchQ(t *testing.T) {
	h := setup(t)
	seedPenyewaLeaseFloor(t, h, h.schemaA, tenantA, 1)
	mk := func(body string) {
		t.Helper()
		code, _, raw := doReq(t, h.router, "POST", "/announcements/", reqOpts{session: h.tokStaffA, body: body})
		if code != http.StatusCreated {
			t.Fatalf("create code=%d body=%s", code, raw)
		}
	}
	mk(`{"title":"Air mati besok","body":"perbaikan pipa lantai 1"}`)
	mk(`{"title":"Kerja bakti","body":"bersih-bersih area parkir"}`)
	mk(`{"title":"Lantai 2 libur","body":"khusus lantai 2","audience":"floor","floor":2}`)

	// Staff searches across all posts.
	code, m, raw := doReq(t, h.router, "GET", "/announcements/?q=Air%20mati", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("staff q=Air mati code=%d total=%v body=%s", code, m["total"], raw)
	}
	// Body match works too (case-insensitive).
	code, m, raw = doReq(t, h.router, "GET", "/announcements/?q=PARKIR", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("staff q=PARKIR code=%d total=%v body=%s", code, m["total"], raw)
	}
	// Penyewa search respects visibility (floor-2 post invisible to floor 1).
	code, m, raw = doReq(t, h.router, "GET", "/announcements/?q=libur", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["total"] != float64(0) {
		t.Fatalf("penyewa q=libur code=%d total=%v body=%s", code, m["total"], raw)
	}
	code, m, raw = doReq(t, h.router, "GET", "/announcements/?q=bakti", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("penyewa q=bakti code=%d total=%v body=%s", code, m["total"], raw)
	}
	// LIKE wildcard in the term is escaped, not treated as "match all".
	code, m, raw = doReq(t, h.router, "GET", "/announcements/?q=%25", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(0) {
		t.Fatalf("staff q=%% code=%d total=%v body=%s", code, m["total"], raw)
	}
	// Over-long term is a 400 with a stable code, not an empty result.
	long := strings.Repeat("a", 201)
	code, m, raw = doReq(t, h.router, "GET", "/announcements/?q="+long, reqOpts{session: h.tokStaffA})
	if code != http.StatusBadRequest || m["code"] != "query_too_long" {
		t.Fatalf("long q code=%d body=%s", code, raw)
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

func TestAnnouncements_DeletePenyewaForbidden(t *testing.T) {
	h := setup(t)
	code, m, raw := doReq(t, h.router, "POST", "/announcements/", reqOpts{session: h.tokStaffA,
		body: `{"title":"Info","body":"isi pengumuman"}`})
	if code != http.StatusCreated {
		t.Fatalf("create announcement code=%d body=%s", code, raw)
	}
	annID, _ := m["id"].(string)

	code, m, raw = doReq(t, h.router, "DELETE", "/announcements/"+annID, reqOpts{session: h.tokTenantA})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa delete announcement code=%d body=%s want 403", code, raw)
	}
	if c, _ := m["code"].(string); c == "" {
		t.Fatalf("penyewa delete announcement missing error code body=%s", raw)
	}

	// The post must remain for staff after the refused delete.
	code, _, raw = doReq(t, h.router, "GET", "/announcements/"+annID, reqOpts{session: h.tokStaffA})
	if code != http.StatusOK {
		t.Fatalf("staff get after refused delete code=%d body=%s want 200", code, raw)
	}
}
