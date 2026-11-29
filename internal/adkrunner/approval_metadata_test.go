package adkrunner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool/toolconfirmation"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
)

type approvalToolContext struct {
	agent.StrictContextMock
}

func (c *approvalToolContext) ToolConfirmation() *toolconfirmation.ToolConfirmation { return nil }

type runnableApprovalTool interface {
	Run(agent.Context, any) (map[string]any, error)
}

func TestApprovalMetadataStaysOutOfBusinessArguments(t *testing.T) {
	const approvalID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	var createdArgs, consumedArgs, ranArgs string
	var runs int
	var ranApproval string
	probe := agentstools.Tool{
		Name:       "mcp_external_mutation",
		Mutating:   true,
		Parameters: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"q":{"type":"string"},"note":{"type":"string"}},"required":["q"]}`),
		Run: func(ctx context.Context, _ string, args json.RawMessage) string {
			runs++
			ranArgs = string(args)
			ranApproval = ApprovalIDFromContext(ctx)
			return "done"
		},
	}
	adapted, err := adaptToolWithApproval(probe, "tenant-a",
		func(_ context.Context, turn approvalTurn, toolName string, args []byte) (string, error) {
			if turn.tenantID != "tenant-a" || toolName != probe.Name {
				t.Fatalf("create identity=%+v tool=%q", turn, toolName)
			}
			createdArgs = string(args)
			return approvalID, nil
		},
		func(_ context.Context, turn approvalTurn, id, toolName string, args []byte) (string, error) {
			if id != approvalID || turn.tenantID != "tenant-a" || toolName != probe.Name {
				t.Fatalf("consume id=%q identity=%+v tool=%q", id, turn, toolName)
			}
			consumedArgs = string(args)
			return "ok", nil
		})
	if err != nil {
		t.Fatal(err)
	}
	ctx := &approvalToolContext{StrictContextMock: agent.NewStrictContextMock(
		withApprovalTurn(context.Background(), &pgxpool.Pool{}, "tenant-a", "user-a", "session-a"),
	)}
	runner := adapted.(runnableApprovalTool)

	out, err := runner.Run(ctx, map[string]any{"q": "hello", "note": "approved business payload"})
	if err != nil {
		t.Fatal(err)
	}
	if out["result"] != "approval_required" || out["approval_id"] != approvalID {
		t.Fatalf("first result=%+v", out)
	}
	if runs != 0 {
		t.Fatal("mutating tool ran before approval")
	}
	if strings.Contains(createdArgs, "approval_id") {
		t.Fatalf("approval metadata entered approved args: %s", createdArgs)
	}

	out, err = runner.Run(ctx, map[string]any{
		"q": "hello", "note": "approved business payload", "approval_id": approvalID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out["result"] != "done" || runs != 1 {
		t.Fatalf("approved result=%+v runs=%d", out, runs)
	}
	if consumedArgs != createdArgs {
		t.Fatalf("consumed args=%s created args=%s", consumedArgs, createdArgs)
	}
	if ranArgs != createdArgs {
		t.Fatalf("tool/MCP business args=%s want exact approved args=%s", ranArgs, createdArgs)
	}
	if strings.Contains(ranArgs, "approval_id") {
		t.Fatalf("approval_id was injected into external business args: %s", ranArgs)
	}
	if ranApproval != approvalID {
		t.Fatalf("approval metadata context=%q want %q", ranApproval, approvalID)
	}
}

func TestApprovalMetadataAbsentBeforeConsume(t *testing.T) {
	base := &agent.StrictContextMock{Ctx: context.Background()}
	if got := ApprovalIDFromContext(withApprovalCapability(base, "two")); got != "two" {
		t.Fatalf("approval context=%q want two", got)
	}
	if got := ApprovalIDFromContext(context.Background()); got != "" {
		t.Fatalf("unapproved context leaked approval id %q", got)
	}
	if got := ApprovalIDFromContext(nil); got != "" {
		t.Fatalf("nil context leaked approval id %q", got)
	}
}
