package notifications

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

func seedNotif(t *testing.T, h *harness, schema, tenant, email, title string) string {
	t.Helper()
	ctx := context.Background()
	var userID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email=$1`,
		testutil.Table(schema, "dblessing_users")), email).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, user_id, kind, title, body, link) VALUES ($1,$2::uuid,'test',$3,'body','/x') RETURNING id::text`,
		testutil.Table(schema, "dblessing_notifications")), tenant, userID, title).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestNotifications_InboxLifecycle(t *testing.T) {
	h := setup(t)
	id1 := seedNotif(t, h, h.schemaA, tenantA, "tenant@a.test", "Pertama")
	seedNotif(t, h, h.schemaA, tenantA, "tenant@a.test", "Kedua")
	seedNotif(t, h, h.schemaA, tenantA, "staff@a.test", "Milik staff")

	// Penyewa sees only own (2), unread count 2.
	code, m, raw := doReq(t, h.router, "GET", "/notifications/", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["total"] != float64(2) || m["unread"] != float64(2) {
		t.Fatalf("list code=%d body=%s", code, raw)
	}
	// Mark one read.
	code, m, raw = doReq(t, h.router, "POST", "/notifications/"+id1+"/read", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["is_read"] != true || m["read_at"] == nil {
		t.Fatalf("read code=%d body=%s", code, raw)
	}
	// Unread filter now 1.
	code, m, _ = doReq(t, h.router, "GET", "/notifications/?unread=true", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("unread filter total=%v want 1", m["total"])
	}
	// Read-all updates the last one.
	code, m, raw = doReq(t, h.router, "POST", "/notifications/read-all", reqOpts{session: h.tokTenantA})
	if code != http.StatusOK || m["updated"] != float64(1) {
		t.Fatalf("read-all code=%d body=%s want updated=1", code, raw)
	}
	// Staff cannot mark penyewa's notification (404, not theirs).
	code, _, _ = doReq(t, h.router, "POST", "/notifications/"+id1+"/read", reqOpts{session: h.tokStaffA})
	if code != http.StatusNotFound {
		t.Fatalf("cross-user read code=%d want 404", code)
	}
	// Staff inbox unaffected (own 1 unread).
	code, m, _ = doReq(t, h.router, "GET", "/notifications/", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(1) || m["unread"] != float64(1) {
		t.Fatalf("staff list total=%v unread=%v", m["total"], m["unread"])
	}
	// Client token has no inbox identity.
	code, _, _ = doReq(t, h.router, "GET", "/notifications/", reqOpts{client: "tok-dbnot-a"})
	if code != http.StatusForbidden {
		t.Fatalf("client token list code=%d want 403", code)
	}
}
