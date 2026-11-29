package adkrunner

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
)

// adaptTool wraps one registry tool as an ADK function tool.
//
// The declaration comes from the tool's own Parameters schema -- the same
// bytes that travel to the provider today -- so the contract the model
// sees is unchanged. tenantID is captured in the closure, which is what
// makes tenant isolation structural: the model never supplies it, so it
// cannot be talked into another tenant's data.
//
// The handler runs the two checks the old loop ran before every execution:
// normalise (defaults, aliases) then hold the call to the advertised
// schema. A rejection comes back as a tool result, not a Go error, so the
// model corrects itself on the next turn instead of aborting the run.
type createApprovalFunc func(context.Context, approvalTurn, string, []byte) (string, error)
type consumeApprovalFunc func(context.Context, approvalTurn, string, string, []byte) (string, error)

func adaptTool(t agentstools.Tool, tenantID string) (tool.Tool, error) {
	return adaptToolWithApproval(t, tenantID, createApproval, consumeApproval)
}

// adaptToolWithApproval keeps the approval backend replaceable in tests while
// production uses the same definer functions for every cached tool.
func adaptToolWithApproval(t agentstools.Tool, tenantID string, create createApprovalFunc, consume consumeApprovalFunc) (tool.Tool, error) {
	params := t.Parameters
	if len(params) == 0 {
		params = json.RawMessage(`{"type":"object"}`)
	}
	if t.Mutating {
		// The approval id is a runtime capability, not a business argument.
		// Expose it in the ADK schema so a model can retry the exact call
		// after a human approves it; adaptTool strips it before validation.
		var doc map[string]any
		if err := json.Unmarshal(params, &doc); err != nil {
			return nil, fmt.Errorf("adkrunner: tool %s has an unparsable schema: %w", t.Name, err)
		}
		props, _ := doc["properties"].(map[string]any)
		if props == nil {
			props = map[string]any{}
		}
		props["approval_id"] = map[string]any{
			"type": "string", "format": "uuid",
			"description": "Human approval capability returned by an approval_required result. Omit on the first call.",
		}
		doc["properties"] = props
		if b, err := json.Marshal(doc); err == nil {
			params = b
		}
	}
	schema := &jsonschema.Schema{}
	if err := json.Unmarshal(params, schema); err != nil {
		return nil, fmt.Errorf("adkrunner: tool %s has an unparsable schema: %w", t.Name, err)
	}
	description := t.Description
	if t.Mutating {
		description += " Human approval is required before this action executes."
	}
	return functiontool.New[map[string]any, map[string]any](
		functiontool.Config{
			Name:        t.Name,
			Description: description,
			InputSchema: schema,
		},
		func(toolCtx agent.Context, args map[string]any) (map[string]any, error) {
			approvalID, _ := args["approval_id"].(string)
			approvalID = strings.TrimSpace(approvalID)
			delete(args, "approval_id")
			raw, err := json.Marshal(args)
			if err != nil {
				return map[string]any{"result": "Error: could not encode arguments: " + err.Error()}, nil
			}
			norm := agentstools.NormaliseArguments(string(raw))
			if verr := agentstools.ValidateArgs(t.Parameters, norm); verr != nil {
				slog.Warn("adkrunner: rejected tool arguments",
					"tenant", tenantID, "tool", t.Name, "err", verr)
				return map[string]any{"result": "Error: invalid arguments — " + verr.Error() + ". Call the tool again with corrected arguments."}, nil
			}
			if t.Mutating {
				turn, ok := approvalTurnFrom(toolCtx)
				if !ok {
					return map[string]any{"result": "Error: approval context unavailable; no action was taken."}, nil
				}
				if approvalID == "" {
					id, err := create(toolCtx, turn, t.Name, []byte(norm))
					if err != nil {
						slog.Error("adkrunner: approval create failed", "tenant", tenantID, "tool", t.Name, "err", err)
						return map[string]any{"result": "Error: approval could not be created; no action was taken."}, nil
					}
					return map[string]any{
						"result":      "approval_required",
						"approval_id": id,
						"expires_in":  int(approvalTTL.Seconds()),
						"message":     "A human must approve this action. Retry the same call with approval_id after approval.",
					}, nil
				}
				status, err := consume(toolCtx, turn, approvalID, t.Name, []byte(norm))
				if err != nil {
					slog.Error("adkrunner: approval consume failed", "tenant", tenantID, "tool", t.Name, "err", err)
					return map[string]any{"result": "Error: approval could not be verified; no action was taken."}, nil
				}
				if status != "ok" {
					return map[string]any{"result": "approval_" + status, "no_action_taken": true}, nil
				}
				// The capability is runtime metadata. Do not inject it into the
				// normalized business arguments sent to native or MCP tools.
				toolCtx = withApprovalCapability(toolCtx, approvalID)
				approvalLabel := approvalID
				if len(approvalLabel) > 8 {
					approvalLabel = approvalLabel[:8]
				}
				slog.Info("adkrunner: approved mutating tool ran", "tenant", tenantID, "tool", t.Name, "approval", approvalLabel)
			}
			out := t.Run(toolCtx, tenantID, norm)
			// Debug only, and guarded: Truncate allocates on every call,
			// and tool results can carry customer PII that must not hit
			// stdout on a production log level.
			if slog.Default().Enabled(toolCtx, slog.LevelDebug) {
				slog.Debug("adkrunner: tool ran",
					"tenant", tenantID, "tool", t.Name,
					"result", agentstools.Truncate(out, 200))
			}
			return map[string]any{"result": out}, nil
		},
	)
}
