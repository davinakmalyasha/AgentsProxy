package adkrunner

import (
	"context"
	"encoding/json"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool/toolconfirmation"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
)

type directToolContext struct {
	agent.StrictContextMock
}

func (c *directToolContext) ToolConfirmation() *toolconfirmation.ToolConfirmation { return nil }

type runnableTool interface {
	Run(agent.Context, any) (map[string]any, error)
}

// Mutating tools execute immediately on the authenticated user's explicit
// instruction — there is no separate human-approval gate. The first call
// must run the tool (no approval_required round-trip).
func TestMutatingToolRunsWithoutApprovalGate(t *testing.T) {
	var runs int
	var ranArgs string
	probe := agentstools.Tool{
		Name:        "mutate_probe",
		Mutating:    true,
		Parameters:  json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"q":{"type":"string"},"note":{"type":"string"}},"required":["q"]}`),
		Description: "probe mutation",
		Run: func(_ context.Context, _ string, args json.RawMessage) string {
			runs++
			ranArgs = string(args)
			return "done"
		},
	}
	adapted, err := adaptTool(probe, "tenant-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Direct-runner caller: seed recency explicitly (the unset
	// default is now fail-closed false; staff chat sets it per turn).
	ctx := &directToolContext{StrictContextMock: agent.NewStrictContextMock(agentstools.WithRecentSession(context.Background(), true))}
	out, err := adapted.(runnableTool).Run(ctx, map[string]any{"q": "hello", "note": "user asked for this"})
	if err != nil {
		t.Fatal(err)
	}
	if out["result"] != "done" || runs != 1 {
		t.Fatalf("mutating tool did not run immediately: out=%+v runs=%d", out, runs)
	}
	if ranArgs != `{"note":"user asked for this","q":"hello"}` && ranArgs != `{"q":"hello","note":"user asked for this"}` {
		t.Fatalf("business args changed in transit: %s", ranArgs)
	}
}
