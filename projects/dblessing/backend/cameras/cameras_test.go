package cameras

import (
	"fmt"
	"net/http"
	"testing"
)

func TestCameras_CRUDAndChecks(t *testing.T) {
	h := setup(t)
	code, m, raw := doReq(t, h.router, "POST", "/cameras/", reqOpts{session: h.tokStaffA,
		body: `{"label":"Lobby Lt.1","floor":1,"position":"dekat pintu","vendor":"Hikvision"}`})
	if code != http.StatusCreated {
		t.Fatalf("create code=%d body=%s", code, raw)
	}
	camID, _ := m["id"].(string)
	if m["status"] != "unknown" {
		t.Fatalf("status=%v want unknown initial", m["status"])
	}
	// Penyewa cannot read registry.
	code, _, _ = doReq(t, h.router, "GET", "/cameras/", reqOpts{session: h.tokTenantA})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa list code=%d want 403", code)
	}
	// Check online: updates cached status + last_checked.
	code, m, raw = doReq(t, h.router, "POST", "/cameras/"+camID+"/checks", reqOpts{session: h.tokStaffA,
		body: `{"status":"online","note":"gambar jelas"}`})
	if code != http.StatusCreated {
		t.Fatalf("check code=%d body=%s", code, raw)
	}
	if m["camera"] == nil {
		t.Fatalf("check response missing camera: %v", m)
	}
	cam, _ := m["camera"].(map[string]any)
	if cam["status"] != "online" || cam["last_checked_at"] == nil {
		t.Fatalf("camera after check=%v", cam)
	}
	// Check offline flips cached status.
	code, m, raw = doReq(t, h.router, "POST", "/cameras/"+camID+"/checks", reqOpts{session: h.tokStaffA,
		body: `{"status":"offline","note":"tidak merespons"}`})
	if code != http.StatusCreated {
		t.Fatalf("check offline code=%d body=%s", code, raw)
	}
	// List history: 2 checks newest first.
	code, m, _ = doReq(t, h.router, "GET", "/cameras/"+camID+"/checks", reqOpts{session: h.tokStaffA})
	items, _ := m["items"].([]any)
	if code != http.StatusOK || len(items) != 2 {
		t.Fatalf("checks code=%d items=%d want 2", code, len(items))
	}
	first, _ := items[0].(map[string]any)
	if first["status"] != "offline" {
		t.Fatalf("newest check=%v want offline first", first["status"])
	}
	// Status filter offline finds it.
	code, m, _ = doReq(t, h.router, "GET", "/cameras/?status=offline", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(1) {
		t.Fatalf("offline filter code=%d total=%v", code, m["total"])
	}
	// Delete tombstones.
	code, _, raw = doReq(t, h.router, "DELETE", "/cameras/"+camID, reqOpts{session: h.tokStaffA})
	if code != http.StatusOK {
		t.Fatalf("delete code=%d body=%s", code, raw)
	}
	code, _, _ = doReq(t, h.router, "GET", "/cameras/"+camID, reqOpts{session: h.tokStaffA})
	if code != http.StatusNotFound {
		t.Fatalf("get deleted code=%d want 404", code)
	}
	_ = fmt.Sprintf
}
