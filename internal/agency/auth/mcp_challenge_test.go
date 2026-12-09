package auth

// WWW-Authenticate challenge contract for /mcp rejections: RFC 6750
// scope guidance on 401/403, and NO challenge off-path (REST clients
// keep the plain envelope behavior they already have).

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMCPChallenge_OnMCPRejectionsOnly(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	// nil pool: missing/invalid bearer rejects before any DB use.
	handler := APIKeyAuth(nil, "agent")(next)

	cases := []struct {
		name       string
		path       string
		auth       string
		wantStatus int
		wantScope  string // "" = no challenge expected
	}{
		{"mcp missing bearer", "/mcp", "", http.StatusUnauthorized, "agent:read"},
		{"mcp invalid format", "/mcp", "Bearer short", http.StatusUnauthorized, "agent:read"},
		{"rest missing bearer", "/api/v1/agent/leads", "", http.StatusUnauthorized, ""},
		{"rest invalid format", "/api/v1/agent/leads", "Bearer short", http.StatusUnauthorized, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status=%d want %d body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			got := rec.Header().Get("WWW-Authenticate")
			if tc.wantScope == "" {
				if got != "" {
					t.Fatalf("unexpected challenge off-path: %q", got)
				}
				return
			}
			if !strings.HasPrefix(got, "Bearer ") || !strings.Contains(got, `scope="`+tc.wantScope+`"`) {
				t.Fatalf("challenge=%q want Bearer with scope %q", got, tc.wantScope)
			}
			if strings.Contains(got, "resource_metadata") {
				t.Fatal("must not advertise resource_metadata: no OAuth AS exists (honest static-key server)")
			}
		})
	}
}
