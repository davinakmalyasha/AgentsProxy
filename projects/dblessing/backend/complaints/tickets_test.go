package complaints

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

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

func TestComplaints_LifecycleAndInternalNotes(t *testing.T) {
	h := setup(t)
	staffID := userIDByEmail(t, h, h.schemaA, "staff@a.test")

	code, m, raw := doReq(t, h.router, "POST", "/complaints/", reqOpts{session: h.tokTenantA,
		body: `{"type":"maintenance","category":"AC","title":"AC kamar mati","body":"tidak dingin sejak kemarin","priority":"high"}`})
	if code != http.StatusCreated {
		t.Fatalf("create code=%d body=%s", code, raw)
	}
	ticketID, _ := m["id"].(string)
	if m["status"] != "open" || m["priority"] != "high" {
		t.Fatalf("ticket=%v", m)
	}
	// Staff assigns + replies internally.
	code, m, raw = doReq(t, h.router, "PATCH", "/complaints/"+ticketID, reqOpts{session: h.tokStaffA,
		body: fmt.Sprintf(`{"status":"assigned","assigned_to":%q}`, staffID)})
	if code != http.StatusOK || m["status"] != "assigned" {
		t.Fatalf("assign code=%d body=%s", code, raw)
	}
	code, _, raw = doReq(t, h.router, "POST", "/complaints/"+ticketID+"/replies", reqOpts{session: h.tokStaffA,
		body: `{"body":"teknisi dijadwalkan besok pagi","is_internal":true}`})
	if code != http.StatusCreated {
		t.Fatalf("internal reply code=%d body=%s", code, raw)
	}
	code, _, raw = doReq(t, h.router, "POST", "/complaints/"+ticketID+"/replies", reqOpts{session: h.tokStaffA,
		body: `{"body":"Halo, teknisi datang besok pukul 09.00 ya."}`})
	if code != http.StatusCreated {
		t.Fatalf("public reply code=%d body=%s", code, raw)
	}
	// Penyewa sees public reply but NOT the internal note.
	code, m, raw = doReq(t, h.router, "GET", "/complaints/"+ticketID, reqOpts{session: h.tokTenantA})
	if code != http.StatusOK {
		t.Fatalf("penyewa get code=%d body=%s", code, raw)
	}
	replies, _ := m["replies"].([]any)
	if len(replies) != 1 {
		t.Fatalf("penyewa replies=%d want 1 (internal hidden) body=%s", len(replies), raw)
	}
	// Staff sees both.
	code, m, _ = doReq(t, h.router, "GET", "/complaints/"+ticketID, reqOpts{session: h.tokStaffA})
	replies, _ = m["replies"].([]any)
	if len(replies) != 2 {
		t.Fatalf("staff replies=%v want 2", m["replies"])
	}
	// Penyewa cannot post internal notes.
	code, _, _ = doReq(t, h.router, "POST", "/complaints/"+ticketID+"/replies", reqOpts{session: h.tokTenantA,
		body: `{"body":"sneaky","is_internal":true}`})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa internal reply code=%d want 403", code)
	}
	// Resolve then penyewa closes own ticket.
	code, _, raw = doReq(t, h.router, "PATCH", "/complaints/"+ticketID, reqOpts{session: h.tokStaffA,
		body: `{"status":"resolved","resolution_note":"Freon diisi, AC dingin lagi"}`})
	if code != http.StatusOK {
		t.Fatalf("resolve code=%d body=%s", code, raw)
	}
	code, m, raw = doReq(t, h.router, "PATCH", "/complaints/"+ticketID, reqOpts{session: h.tokTenantA,
		body: `{"status":"closed"}`})
	if code != http.StatusOK || m["status"] != "closed" {
		t.Fatalf("penyewa close code=%d body=%s", code, raw)
	}
	// Penyewa patching other fields is refused.
	code, _, _ = doReq(t, h.router, "PATCH", "/complaints/"+ticketID, reqOpts{session: h.tokTenantA,
		body: `{"priority":"low"}`})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa priority patch code=%d want 403", code)
	}
	// Cross-tenant: B staff cannot see A's ticket.
	code, _, _ = doReq(t, h.router, "GET", "/complaints/"+ticketID, reqOpts{session: h.tokOwnerB})
	if code != http.StatusNotFound {
		t.Fatalf("cross-tenant get code=%d want 404", code)
	}
}

func TestComplaints_CreateGuards(t *testing.T) {
	h := setup(t)
	// Staff cannot create tickets (penyewa-only).
	code, _, _ := doReq(t, h.router, "POST", "/complaints/", reqOpts{session: h.tokStaffA,
		body: `{"type":"complaint","title":"x"}`})
	if code != http.StatusForbidden {
		t.Fatalf("staff create code=%d want 403", code)
	}
	// Bad type.
	code, _, _ = doReq(t, h.router, "POST", "/complaints/", reqOpts{session: h.tokTenantA,
		body: `{"type":"other","title":"x"}`})
	if code != http.StatusBadRequest {
		t.Fatalf("bad type code=%d want 400", code)
	}
	// Camera must exist in tenant.
	code, _, _ = doReq(t, h.router, "POST", "/complaints/", reqOpts{session: h.tokTenantA,
		body: `{"type":"complaint","title":"maling","camera_id":"00000000-0000-0000-0000-000000000999"}`})
	if code != http.StatusBadRequest {
		t.Fatalf("unknown camera code=%d want 400", code)
	}
}
