package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	agencyauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
)

type scopeRoundTripper struct {
	base http.RoundTripper
	key  string
}

func (t scopeRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.Header.Set("X-Test-Scopes", t.key)
	return t.base.RoundTrip(clone)
}

func TestAgencyToolScopePolicy(t *testing.T) {
	for name, scopes := range agencyToolScopes {
		if len(scopes) == 0 {
			t.Errorf("tool %q has no scope policy", name)
		}
	}
	if got := agencyToolScopes["whatsapp_send"]; len(got) != 2 || got[1] != "comms:send" {
		t.Fatalf("whatsapp_send scopes=%v, want write + comms:send", got)
	}
	if got := agencyToolScopes["email_send"]; len(got) != 2 || got[1] != "comms:send" {
		t.Fatalf("email_send scopes=%v, want write + comms:send", got)
	}
}

func TestMCPEnforcesPerToolScopes(t *testing.T) {
	cases := []struct {
		name   string
		scopes string
		tool   string
		args   map[string]any
		want   string
	}{
		{name: "write key cannot read", scopes: "agent:write", tool: "lead_list", want: "agent:read"},
		{name: "read key cannot write", scopes: "agent:read", tool: "lead_update", args: map[string]any{"id": 1}, want: "agent:write"},
		{name: "write key cannot send", scopes: "agent:write", tool: "whatsapp_send", args: map[string]any{"to": "+6281", "message": "hi"}, want: "comms:send"},
		{name: "read and comms cannot send", scopes: "agent:read,comms:send", tool: "email_send", args: map[string]any{"to": "a@example.invalid", "subject": "x", "html": "x"}, want: "agent:write"},
		{name: "legacy agent cannot send without comms", scopes: "agent", tool: "whatsapp_send", args: map[string]any{"to": "+6281", "message": "hi"}, want: "comms:send"},
		{name: "explicit comms passes authorization", scopes: "agent:write,comms:send", tool: "whatsapp_send", args: map[string]any{"to": "+6281", "message": "hi"}, want: "delivery is not configured"},
		{name: "legacy agent plus comms passes authorization", scopes: "agent,comms:send", tool: "email_send", args: map[string]any{"to": "a@example.invalid", "subject": "x", "html": "x"}, want: "delivery is not configured"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			base := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
				return Build(Deps{})
			}, &mcp.StreamableHTTPOptions{Stateless: true})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if raw := r.Header.Get("X-Test-Scopes"); raw != "" {
					scopes := strings.Split(raw, ",")
					for i := range scopes {
						scopes[i] = strings.TrimSpace(scopes[i])
					}
					r = r.WithContext(agencyauth.WithActor(r.Context(), agencyauth.Actor{Type: "agent", Scopes: scopes}))
				}
				base.ServeHTTP(w, r)
			}))
			defer srv.Close()

			client := mcp.NewClient(&mcp.Implementation{Name: "scope-test", Version: "1"}, nil)
			session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:             srv.URL,
				DisableStandaloneSSE: true,
				HTTPClient: &http.Client{Transport: scopeRoundTripper{
					base: http.DefaultTransport,
					key:  tc.scopes,
				}},
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			if err != nil {
				t.Fatal(err)
			}
			if !res.IsError {
				t.Fatalf("result=%+v, want tool error", res)
			}
			var text strings.Builder
			for _, content := range res.Content {
				if v, ok := content.(*mcp.TextContent); ok {
					text.WriteString(v.Text)
				}
			}
			if !strings.Contains(text.String(), tc.want) {
				t.Fatalf("tool error=%q, want substring %q", text.String(), tc.want)
			}
		})
	}
}
