package adkrunner

import (
	"encoding/json"
	"fmt"
	"log/slog"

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
//
// Mutating tools execute immediately on the authenticated user's explicit
// instruction in chat — the request itself is the authorization, on top
// of the role toolsets (a role that should not write never sees the tool)
// and the per-role daily caps. There is no separate human-approval gate:
// the dashboard chat is a staff-only surface and the person typing is the
// person accountable for the instruction.
func adaptTool(t agentstools.Tool, tenantID string) (tool.Tool, error) {
	params := t.Parameters
	if len(params) == 0 {
		params = json.RawMessage(`{"type":"object"}`)
	}
	schema := &jsonschema.Schema{}
	if err := json.Unmarshal(params, schema); err != nil {
		return nil, fmt.Errorf("adkrunner: tool %s has an unparsable schema: %w", t.Name, err)
	}
	return functiontool.New[map[string]any, map[string]any](
		functiontool.Config{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schema,
		},
		func(toolCtx agent.Context, args map[string]any) (map[string]any, error) {
			// Step-up parity for chat: a session outside the recent-auth
			// window keeps read tools but cannot mutate. Enforced at
			// execution (the cached toolset is shared across turns).
			if t.Mutating && !agentstools.RecentSessionFromContext(toolCtx) {
				return map[string]any{"result": "Error: sesi Anda sudah tidak baru — tindakan yang mengubah data dinonaktifkan. Masuk kembali (kata sandi/kode MFA) lalu coba lagi."}, nil
			}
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
