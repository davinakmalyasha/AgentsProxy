package shared

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
)

// Forced rotation is enforced server-side: a flagged session may
// only reach the self password patch; everything else 403s before
// any handler logic runs.
func TestRequireIdentity_MustChangePasswordGate(t *testing.T) {
	mkReq := func(method, path string, mustChange bool) *http.Request {
		r := httptest.NewRequest(method, path, nil)
		id := &clientctx.Identity{
			UserID:             "u1",
			Role:               "pegawai",
			Tenant:             "dblessing",
			MustChangePassword: mustChange,
		}
		return r.WithContext(clientctx.With(r.Context(), id))
	}

	// Flagged + ordinary route → 403.
	rec := httptest.NewRecorder()
	if idn := RequireIdentity(rec, mkReq("GET", "/v1/p/dblessing/payments/", true)); idn != nil {
		t.Fatalf("flagged GET returned identity %v", idn)
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("flagged GET code=%d want 403", rec.Code)
	}

	// Flagged + self password patch → admitted (rotation path).
	rec = httptest.NewRecorder()
	if idn := RequireIdentity(rec, mkReq("PATCH", "/v1/p/dblessing/users/u1", true)); idn == nil {
		t.Fatalf("flagged PATCH users rejected code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Flagged + GET on users (list) is NOT the rotation path → 403.
	rec = httptest.NewRecorder()
	if idn := RequireIdentity(rec, mkReq("GET", "/v1/p/dblessing/users/", true)); idn != nil {
		t.Fatalf("flagged GET users returned identity")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("flagged GET users code=%d want 403", rec.Code)
	}

	// Unflagged → admitted everywhere.
	rec = httptest.NewRecorder()
	if idn := RequireIdentity(rec, mkReq("GET", "/v1/p/dblessing/payments/", false)); idn == nil {
		t.Fatalf("unflagged GET rejected code=%d", rec.Code)
	}
}
