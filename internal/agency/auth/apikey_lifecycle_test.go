package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
)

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

func TestHasAgentToolScopes(t *testing.T) {
	if !HasAgentToolScopes([]string{"agent:read"}, []string{"agent:read"}) {
		t.Fatal("read capability should allow a read tool")
	}
	if HasAgentToolScopes([]string{"agent:write"}, []string{"agent:read"}) {
		t.Fatal("write capability must not imply read")
	}
	if !HasAgentToolScopes([]string{"agent"}, []string{"agent:read", "agent:write"}) {
		t.Fatal("legacy agent scope should retain agent read/write compatibility")
	}
	if HasAgentToolScopes([]string{"agent"}, []string{"comms:send"}) {
		t.Fatal("legacy agent scope must not imply outbound comms")
	}
	if !HasAgentToolScopes([]string{"agent:write", "comms:send"}, []string{"agent:write", "comms:send"}) {
		t.Fatal("explicit write and comms capabilities should allow a comms tool")
	}
}

func TestAPIKeyScopeAllowedMCPDoesNotInferFromVerb(t *testing.T) {
	mcp := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	if !apiKeyScopeAllowed([]string{"agent:read"}, "agent", mcp) {
		t.Fatal("read-only key should reach MCP per-tool authorization")
	}
	if !apiKeyScopeAllowed([]string{"agent:write"}, "agent", mcp) {
		t.Fatal("write-only key should reach MCP per-tool authorization")
	}
	if apiKeyScopeAllowed([]string{"comms:send"}, "agent", mcp) {
		t.Fatal("comms alone must not grant the agent tool surface")
	}
	rest := httptest.NewRequest(http.MethodPost, "/api/v1/agent/orders", nil)
	if apiKeyScopeAllowed([]string{"agent:read"}, "agent", rest) {
		t.Fatal("ordinary REST writes must still require a write capability")
	}
}

func TestAPIKeyCIDRUsesTrustedCallerIP(t *testing.T) {
	t.Setenv("VERCEL", "")
	requestip.ConfigureTrustedProxiesWithMode([]string{"10.0.0.0/8"}, "overwrite")
	t.Cleanup(func() { requestip.ConfigureTrustedProxies(nil) })

	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.RemoteAddr = "10.0.0.2:443"
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := requestip.ClientIP(r); got != "203.0.113.9" {
		t.Fatalf("trusted caller IP = %q", got)
	}
	if !apiKeyIPAllowed([]string{"203.0.113.0/24"}, requestip.ClientIP(r)) {
		t.Fatal("CIDR should be evaluated against the caller, not proxy 10.0.0.2")
	}
	if apiKeyIPAllowed([]string{"10.0.0.0/8"}, requestip.ClientIP(r)) {
		t.Fatal("proxy-only CIDR unexpectedly matched the forwarded caller")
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
