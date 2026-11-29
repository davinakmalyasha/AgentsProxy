package agentstools

import "testing"

func TestValidTenantObjectKey(t *testing.T) {
	cases := []struct {
		tenant string
		key    string
		ok     bool
	}{
		{"acme", "reports/acme/2026-11/x.xlsx", true},
		{"acme", "reports/other/2026-11/x.xlsx", false},
		{"acme", "reports/acme/../other/x.xlsx", false},
		{"acme", "reports/acme/2026-11/x.pdf", false},
		{"acme", "uploads/acme/x.xlsx", false},
	}
	for _, tc := range cases {
		if got := validTenantObjectKey(tc.tenant, tc.key); got != tc.ok {
			t.Errorf("validTenantObjectKey(%q, %q) = %v, want %v",
				tc.tenant, tc.key, got, tc.ok)
		}
	}
}
