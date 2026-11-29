package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	platformauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
)

func TestDashboardRejectsNonSuperadmin(t *testing.T) {
	h := NewHandler(nil, nil, nil, nil, "")
	for _, role := range []string{"CLIENT", "EDITOR", "AGENT"} {
		req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
		req = req.WithContext(platformauth.WithActor(req.Context(), platformauth.Actor{
			Type: "user", UserID: 1, Role: role,
		}))
		rec := httptest.NewRecorder()
		h.dashboard(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("role %s: status = %d, want 403", role, rec.Code)
		}
	}
}
