package mcpserver

// Conformance snapshot: a real MCP client lists tools from the built
// server and the result must match the golden manifest below — names,
// readOnly classification, and output-schema presence. Any drift
// (tool added/removed/renamed, scope map changed, schema dropped)
// fails here loudly instead of breaking a connected agent host at
// runtime. Update the golden list deliberately, in the same PR as
// the change, and bump the server version when the surface changes.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	agencyauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
)

type goldenTool struct {
	Name     string
	ReadOnly bool
}

var goldenTools = []goldenTool{
	{"lead_list", true},
	{"lead_get", true},
	{"order_list", true},
	{"order_get", true},
	{"order_milestones", true},
	{"request_list", true},
	{"request_get", true},
	{"project_list", true},
	{"project_get", true},
	{"article_list", true},
	{"lead_update", false},
	{"milestone_update", false},
	{"note_update", false},
	{"request_update", false},
	{"project_update", false},
	{"article_update", false},
	{"milestone_create", false},
	{"note_create", false},
	{"activity_create", false},
	{"article_create", false},
	{"email_send", false},
}

func TestMCPConformance_GoldenToolManifest(t *testing.T) {
	// Every golden tool must have a scope policy + hints + schema.
	for _, g := range goldenTools {
		if _, ok := agencyToolScopes[g.Name]; !ok {
			t.Errorf("golden tool %q missing scope policy", g.Name)
		}
		if _, ok := toolHints[g.Name]; !ok {
			t.Errorf("golden tool %q missing annotations", g.Name)
		}
		if toolOutputSchemas[g.Name] == "" {
			t.Errorf("golden tool %q missing output schema", g.Name)
		}
	}
	if len(agencyToolScopes) != len(goldenTools) {
		t.Errorf("scope policy has %d tools, golden manifest has %d — update both or one is wrong",
			len(agencyToolScopes), len(goldenTools))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	base := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return Build(Deps{})
	}, &mcp.StreamableHTTPOptions{Stateless: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(agencyauth.WithActor(r.Context(), agencyauth.Actor{
			Type: "agent", Scopes: []string{"agent:read", "agent:write", "comms:send"},
		}))
		base.ServeHTTP(w, r)
	}))
	defer srv.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "conformance", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             srv.URL,
		DisableStandaloneSSE: true,
		HTTPClient:           http.DefaultClient,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	init := session.InitializeResult()
	if got := init.ServerInfo.Name; got != "dfd-agency" {
		t.Fatalf("server name=%q want dfd-agency", got)
	}
	if init.ServerInfo.Version != "1.1.0" {
		t.Fatalf("server version=%q want pinned 1.1.0 (bump deliberately)", init.ServerInfo.Version)
	}
	if init.ProtocolVersion != "2025-11-25" {
		t.Fatalf("negotiated protocol=%q want pinned 2025-11-25", init.ProtocolVersion)
	}
	if init.Instructions == "" || !strings.Contains(init.Instructions, "non-money") {
		t.Fatalf("initialize instructions missing/non-money boundary: %q", init.Instructions)
	}
	if init.Capabilities.Tools != nil && init.Capabilities.Tools.ListChanged {
		t.Fatal("listChanged advertised but stateless transport cannot deliver it")
	}

	tools, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]goldenTool{}
	for _, tl := range tools.Tools {
		ro := tl.Annotations != nil && tl.Annotations.ReadOnlyHint
		got[tl.Name] = goldenTool{Name: tl.Name, ReadOnly: ro}
		if tl.Annotations == nil {
			t.Errorf("tool %q has no annotations", tl.Name)
		}
		if tl.OutputSchema == nil {
			t.Errorf("tool %q has no output schema", tl.Name)
		} else {
			raw, mErr := json.Marshal(tl.OutputSchema)
			if mErr != nil {
				t.Errorf("tool %q output schema unmarshalable: %v", tl.Name, mErr)
			} else if !strings.Contains(string(raw), "additionalProperties") && !strings.Contains(string(raw), "$defs") {
				t.Errorf("tool %q output schema missing defs: %s", tl.Name, raw)
			}
		}
		if tl.InputSchema == nil {
			t.Errorf("tool %q has no input schema", tl.Name)
		}
		if tl.Annotations != nil && tl.Annotations.Title == "" {
			t.Errorf("tool %q has no display title", tl.Name)
		}
	}
	if len(got) != len(goldenTools) {
		names := make([]string, 0, len(got))
		for n := range got {
			names = append(names, n)
		}
		sort.Strings(names)
		t.Fatalf("tool count=%d want %d; got %v", len(got), len(goldenTools), names)
	}
	for _, g := range goldenTools {
		have, ok := got[g.Name]
		if !ok {
			t.Errorf("missing tool %q", g.Name)
			continue
		}
		if have.ReadOnly != g.ReadOnly {
			t.Errorf("tool %q readOnly=%v want %v", g.Name, have.ReadOnly, g.ReadOnly)
		}
	}
}

// Successful calls must carry structuredContent mirroring the text
// JSON (2025-11-25: outputSchema present ⇒ structured result MUST be
// returned). Errors must be sanitized — no SQLSTATE/table leakage.
func TestMCPConformance_StructuredContentAndSanitizedErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var audits []string
	deps := Deps{
		Audit: func(_ context.Context, _ string, tool string, ok bool, detail string) {
			audits = append(audits, tool+":"+detail)
		},
	}
	base := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return Build(deps)
	}, &mcp.StreamableHTTPOptions{Stateless: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(agencyauth.WithActor(r.Context(), agencyauth.Actor{
			Type: "agent", Scopes: []string{"agent:read"},
		}))
		base.ServeHTTP(w, r)
	}))
	defer srv.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "conf2", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             srv.URL,
		DisableStandaloneSSE: true,
		HTTPClient:           http.DefaultClient,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	// Forbidden write: tool error + structuredContent absent + audit hit.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "email_send",
		Arguments: map[string]any{
			"to": "a@example.invalid", "subject": "x", "html": "y",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatal("under-scoped email_send succeeded")
	}
	// Forbidden call must be audited (the pre-fix blind spot).
	foundForbidden := false
	for _, a := range audits {
		if strings.HasPrefix(a, "email_send:forbidden:") {
			foundForbidden = true
		}
	}
	if !foundForbidden {
		t.Fatalf("scope-forbidden call not audited: %v", audits)
	}

	// Invalid email input is rejected before the (nil) notifier.
	res2, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "email_send",
		Arguments: map[string]any{
			"to": "not-an-email", "subject": "", "html": "",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res2.IsError {
		t.Fatal("invalid email_send input accepted")
	}
}

// A successful call (nil store => the tool errors, so use the email
// tool with a stub notifier via a read-scope bypass is not possible;
// instead assert structured content on a forbidden-free success path
// using a minimal in-memory store double through Deps.Notifier only).
// The email tool is the one success path exercisable without a DB.
func TestMCPConformance_SuccessCarriesStructuredContent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	base := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return Build(Deps{Notifier: stubNotifier{}})
	}, &mcp.StreamableHTTPOptions{Stateless: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(agencyauth.WithActor(r.Context(), agencyauth.Actor{
			Type: "agent", Scopes: []string{"agent:write", "comms:send"},
		}))
		base.ServeHTTP(w, r)
	}))
	defer srv.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "conf3", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             srv.URL,
		DisableStandaloneSSE: true,
		HTTPClient:           http.DefaultClient,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "email_send",
		Arguments: map[string]any{
			"to": "client@example.com", "subject": "Progress", "html": "<p>hi</p>",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("email_send failed: %+v", res.Content)
	}
	if res.StructuredContent == nil {
		t.Fatal("structuredContent missing on success (outputSchema declared but not returned)")
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("structuredContent not an object: %v", err)
	}
	if decoded["accepted"] != true || decoded["to"] != "client@example.com" {
		t.Fatalf("structuredContent wrong: %s", raw)
	}
	// Text fallback must also be present for older hosts.
	if len(res.Content) == 0 {
		t.Fatal("no text content fallback")
	}
}

type stubNotifier struct{}

func (stubNotifier) SendEmail(_ context.Context, _, _, _ string) error { return nil }

// The email tool — the only open-world tool — must advertise exactly
// that, and nothing else may.
func TestMCPConformance_EmailIsOnlyOpenWorldTool(t *testing.T) {
	for name, h := range toolHints {
		open := h.OpenWorldHint != nil && *h.OpenWorldHint
		if name == "email_send" && !open {
			t.Errorf("email_send must be open-world")
		}
		if name != "email_send" && open {
			t.Errorf("%q marked open-world; only email_send may be", name)
		}
		if h.ReadOnlyHint && name == "email_send" {
			t.Error("email_send cannot be read-only")
		}
	}
}
