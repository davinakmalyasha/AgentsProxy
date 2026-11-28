package auth

import "testing"

func TestHasScopeRejectsWildcard(t *testing.T) {
	if HasScope([]string{"*"}, "agent") {
		t.Fatal("wildcard must not grant agent")
	}
	if !HasScope([]string{"agent", "comms:send"}, "agent") {
		t.Fatal("explicit scope missing")
	}
}

func TestHasScopeForMethod(t *testing.T) {
	if !HasScopeForMethod([]string{"agent:read"}, "agent", "GET") {
		t.Fatal("read key should allow GET")
	}
	if HasScopeForMethod([]string{"agent:read"}, "agent", "POST") {
		t.Fatal("read key should not allow POST")
	}
	if !HasScopeForMethod([]string{"agent:write"}, "agent", "POST") {
		t.Fatal("write key should allow POST")
	}
}

func TestAPIKeyIPAllowed(t *testing.T) {
	cases := []struct {
		cidrs []string
		ip    string
		want  bool
	}{
		{nil, "203.0.113.9", true},
		{[]string{"203.0.113.0/24"}, "203.0.113.9", true},
		{[]string{"203.0.113.0/24"}, "203.0.114.9", false},
		{[]string{"2001:db8::/32"}, "2001:db8::1", true},
		{[]string{"::ffff:203.0.113.0/120"}, "203.0.113.9", true},
		{[]string{"bad"}, "203.0.113.9", false},
		{[]string{"203.0.113.0/24"}, "not-an-ip", false},
	}
	for _, tc := range cases {
		if got := apiKeyIPAllowed(tc.cidrs, tc.ip); got != tc.want {
			t.Errorf("apiKeyIPAllowed(%v,%q)=%v want %v", tc.cidrs, tc.ip, got, tc.want)
		}
	}
}
