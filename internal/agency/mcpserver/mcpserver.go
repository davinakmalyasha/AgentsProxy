// Package mcpserver exposes the DFD agency operations as MCP tools.
//
// The tool surface mirrors the Stark dfd_bridge contract so external agents
// can use MCP instead of the HTTP bridge. All tools are non-money operations.
package mcpserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/davinakmalyasha/agents-proxy/internal/agency/agent"
	agencyauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
)

// agencyToolScopes is an explicit capability policy, not an inference from
// tool names or the MCP HTTP verb. A new tool without an entry fails closed.
var agencyToolScopes = map[string][]string{
	"lead_list":        {"agent:read"},
	"lead_get":         {"agent:read"},
	"lead_update":      {"agent:write"},
	"order_list":       {"agent:read"},
	"order_get":        {"agent:read"},
	"order_milestones": {"agent:read"},
	"milestone_create": {"agent:write"},
	"milestone_update": {"agent:write"},
	"note_create":      {"agent:write"},
	"note_update":      {"agent:write"},
	"activity_create":  {"agent:write"},
	"request_list":     {"agent:read"},
	"request_get":      {"agent:read"},
	"request_update":   {"agent:write"},
	"project_list":     {"agent:read"},
	"project_get":      {"agent:read"},
	"project_update":   {"agent:write"},
	"article_list":     {"agent:read"},
	"article_create":   {"agent:write"},
	"article_update":   {"agent:write"},
	"email_send":       {"agent:write", "comms:send"},
}

// toolHints classifies every tool for MCP clients (agent hosts gate
// writes on these). Reads are read-only; updates are idempotent writes;
// creates are additive; email_send reaches the open world (real mail)
// and is not idempotent (a retry sends a second copy).
var toolHints = map[string]mcp.ToolAnnotations{
	"lead_list":        {ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	"lead_get":         {ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	"order_list":       {ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	"order_get":        {ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	"order_milestones": {ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	"request_list":     {ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	"request_get":      {ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	"project_list":     {ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	"project_get":      {ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	"article_list":     {ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},

	"lead_update":      {DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	"milestone_update": {DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	"note_update":      {DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	"request_update":   {DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	"project_update":   {DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	"article_update":   {DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(false)},

	"milestone_create": {DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	"note_create":      {DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	"activity_create":  {DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	"article_create":   {DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},

	"email_send": {DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(true)},
}

func boolPtr(b bool) *bool { return &b }

// Deps are the MCP server dependencies.
type Deps struct {
	Store    *agent.Store
	Logger   *slog.Logger
	Notifier interface {
		SendEmail(ctx context.Context, to, subject, html string) error
	}
	// Audit (optional) records every authorized tool call into
	// audit_logs: actor key id, tool name, outcome. Nil disables it
	// (tests). Failures are logged, never fatal to the tool call.
	Audit func(ctx context.Context, apiKeyID, tool string, ok bool, detail string)
}

// Build creates the MCP server with every agency tool registered.
func Build(d Deps) *mcp.Server {
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	_ = logger
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "dfd-agency",
		Version: "1.1.0",
	}, nil)

	// -- Leads ------------------------------------------------------------
	type leadListIn struct {
		Status string `json:"status,omitempty" jsonschema:"optional status filter"`
		Limit  int    `json:"limit,omitempty" jsonschema:"max rows"`
		Offset int    `json:"offset,omitempty" jsonschema:"skip rows"`
	}
	addTool(d, server, "lead_list", "List sales leads, newest first. Optional status filter.", func(ctx context.Context, _ *mcp.CallToolRequest, in leadListIn) (*mcp.CallToolResult, error) {
		leads, err := d.Store.ListLeads(ctx, in.Status, orDefault(in.Limit, 50), in.Offset)
		return jsonResult(leads, err)
	})
	type leadGetIn struct {
		ID int64 `json:"id" jsonschema:"lead id"`
	}
	addTool(d, server, "lead_get", "Get one sales lead by id.", func(ctx context.Context, _ *mcp.CallToolRequest, in leadGetIn) (*mcp.CallToolResult, error) {
		lead, err := d.Store.GetLead(ctx, in.ID)
		return jsonResult(lead, err)
	})
	type leadUpdateIn struct {
		ID           int64   `json:"id" jsonschema:"lead id"`
		Name         *string `json:"name,omitempty"`
		Whatsapp     *string `json:"whatsapp,omitempty"`
		BusinessName *string `json:"businessName,omitempty"`
		Message      *string `json:"message,omitempty"`
		Status       *string `json:"status,omitempty"`
	}
	addTool(d, server, "lead_update", "Update a sales lead (name, whatsapp, business, message, status).", func(ctx context.Context, _ *mcp.CallToolRequest, in leadUpdateIn) (*mcp.CallToolResult, error) {
		lead, err := d.Store.UpdateLead(ctx, in.ID, agent.UpdateLeadRequest{
			Name: in.Name, Whatsapp: in.Whatsapp, BusinessName: in.BusinessName,
			Message: in.Message, Status: in.Status,
		})
		return jsonResult(lead, err)
	})

	// -- Orders -----------------------------------------------------------
	type orderListIn struct {
		Status string `json:"status,omitempty"`
		Limit  int    `json:"limit,omitempty"`
		Offset int    `json:"offset,omitempty"`
	}
	addTool(d, server, "order_list", "List customer orders, newest first. Optional status filter.", func(ctx context.Context, _ *mcp.CallToolRequest, in orderListIn) (*mcp.CallToolResult, error) {
		orders, err := d.Store.ListOrders(ctx, in.Status, orDefault(in.Limit, 50), in.Offset)
		return jsonResult(orders, err)
	})
	type orderGetIn struct {
		ID string `json:"id" jsonschema:"order uuid"`
	}
	addTool(d, server, "order_get", "Get one order with lead and package context.", func(ctx context.Context, _ *mcp.CallToolRequest, in orderGetIn) (*mcp.CallToolResult, error) {
		order, err := d.Store.GetOrder(ctx, in.ID)
		return jsonResult(order, err)
	})
	type orderMilestonesIn struct {
		OrderID string `json:"orderId" jsonschema:"order uuid"`
	}
	addTool(d, server, "order_milestones", "List production milestones for an order.", func(ctx context.Context, _ *mcp.CallToolRequest, in orderMilestonesIn) (*mcp.CallToolResult, error) {
		milestones, err := d.Store.ListMilestones(ctx, in.OrderID)
		return jsonResult(milestones, err)
	})

	// -- Milestones -------------------------------------------------------
	type milestoneCreateIn struct {
		OrderID      string  `json:"orderId" jsonschema:"order uuid"`
		Title        string  `json:"title"`
		Description  *string `json:"description,omitempty"`
		Category     *string `json:"category,omitempty"`
		NotifyClient *bool   `json:"notifyClient,omitempty"`
	}
	addTool(d, server, "milestone_create", "Create a production milestone on an order.", func(ctx context.Context, _ *mcp.CallToolRequest, in milestoneCreateIn) (*mcp.CallToolResult, error) {
		milestone, err := d.Store.CreateMilestone(ctx, in.OrderID, agent.CreateMilestoneRequest{
			Title: in.Title, Description: in.Description, Category: in.Category, NotifyClient: in.NotifyClient,
		})
		return jsonResult(milestone, err)
	})
	type milestoneUpdateIn struct {
		ID           int64   `json:"id"`
		Title        *string `json:"title,omitempty"`
		Description  *string `json:"description,omitempty"`
		Category     *string `json:"category,omitempty"`
		Status       *string `json:"status,omitempty"`
		NotifyClient *bool   `json:"notifyClient,omitempty"`
	}
	addTool(d, server, "milestone_update", "Update a milestone (title, status, category, notifyClient).", func(ctx context.Context, _ *mcp.CallToolRequest, in milestoneUpdateIn) (*mcp.CallToolResult, error) {
		milestone, err := d.Store.UpdateMilestone(ctx, in.ID, agent.UpdateMilestoneRequest{
			Title: in.Title, Description: in.Description, Category: in.Category,
			Status: in.Status, NotifyClient: in.NotifyClient,
		})
		return jsonResult(milestone, err)
	})

	// -- Notes & activity ---------------------------------------------------
	type noteCreateIn struct {
		OrderID  string `json:"orderId" jsonschema:"order uuid"`
		Content  string `json:"content"`
		IsPublic *bool  `json:"isPublic,omitempty"`
		IsClient *bool  `json:"isClient,omitempty"`
	}
	addTool(d, server, "note_create", "Post a timeline note on an order.", func(ctx context.Context, _ *mcp.CallToolRequest, in noteCreateIn) (*mcp.CallToolResult, error) {
		note, err := d.Store.CreateNote(ctx, in.OrderID, agent.CreateNoteRequest{
			Content: in.Content, IsPublic: in.IsPublic, IsClient: in.IsClient,
		})
		return jsonResult(note, err)
	})
	type noteUpdateIn struct {
		ID      int64  `json:"id"`
		Content string `json:"content"`
	}
	addTool(d, server, "note_update", "Edit a timeline note.", func(ctx context.Context, _ *mcp.CallToolRequest, in noteUpdateIn) (*mcp.CallToolResult, error) {
		content := in.Content
		note, err := d.Store.UpdateNote(ctx, in.ID, agent.UpdateNoteRequest{Content: &content})
		return jsonResult(note, err)
	})
	type activityCreateIn struct {
		OrderID string `json:"orderId" jsonschema:"order uuid"`
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	addTool(d, server, "activity_create", "Record an immutable timeline event on an order.", func(ctx context.Context, _ *mcp.CallToolRequest, in activityCreateIn) (*mcp.CallToolResult, error) {
		activity, err := d.Store.CreateActivity(ctx, in.OrderID, agent.CreateActivityRequest{
			Type: in.Type, Message: in.Message,
		})
		return jsonResult(activity, err)
	})

	// -- Requests -----------------------------------------------------------
	type requestListIn struct {
		Status string `json:"status,omitempty"`
		Limit  int    `json:"limit,omitempty"`
		Offset int    `json:"offset,omitempty"`
	}
	addTool(d, server, "request_list", "List client requests. Optional status filter.", func(ctx context.Context, _ *mcp.CallToolRequest, in requestListIn) (*mcp.CallToolResult, error) {
		requests, err := d.Store.ListRequests(ctx, in.Status, orDefault(in.Limit, 50), in.Offset)
		return jsonResult(requests, err)
	})
	type requestGetIn struct {
		ID int64 `json:"id"`
	}
	addTool(d, server, "request_get", "Get one client request.", func(ctx context.Context, _ *mcp.CallToolRequest, in requestGetIn) (*mcp.CallToolResult, error) {
		request, err := d.Store.GetRequest(ctx, in.ID)
		return jsonResult(request, err)
	})
	type requestUpdateIn struct {
		ID        int64   `json:"id"`
		Status    *string `json:"status,omitempty"`
		AdminNote *string `json:"adminNote,omitempty"`
		DriveURL  *string `json:"driveUrl,omitempty"`
	}
	addTool(d, server, "request_update", "Decide or annotate a client request (status, adminNote, driveUrl).", func(ctx context.Context, _ *mcp.CallToolRequest, in requestUpdateIn) (*mcp.CallToolResult, error) {
		request, err := d.Store.UpdateRequest(ctx, in.ID, agent.UpdateRequestRequest{
			Status: in.Status, AdminNote: in.AdminNote, DriveURL: in.DriveURL,
		})
		return jsonResult(request, err)
	})

	// -- Projects -----------------------------------------------------------
	type projectListIn struct {
		Limit  int `json:"limit,omitempty"`
		Offset int `json:"offset,omitempty"`
	}
	addTool(d, server, "project_list", "List portfolio projects.", func(ctx context.Context, _ *mcp.CallToolRequest, in projectListIn) (*mcp.CallToolResult, error) {
		projects, err := d.Store.ListProjects(ctx, orDefault(in.Limit, 50), in.Offset)
		return jsonResult(projects, err)
	})
	type projectGetIn struct {
		ID int64 `json:"id"`
	}
	addTool(d, server, "project_get", "Get one portfolio project.", func(ctx context.Context, _ *mcp.CallToolRequest, in projectGetIn) (*mcp.CallToolResult, error) {
		project, err := d.Store.GetProject(ctx, in.ID)
		return jsonResult(project, err)
	})
	type projectUpdateIn struct {
		ID                int64   `json:"id"`
		TestimonialQuote  *string `json:"testimonialQuote,omitempty"`
		TestimonialAuthor *string `json:"testimonialAuthor,omitempty"`
		MaintenanceStatus *string `json:"maintenanceStatus,omitempty"`
		IsFeatured        *bool   `json:"isFeatured,omitempty"`
	}
	addTool(d, server, "project_update", "Update a portfolio project (testimonial, featured, maintenance).", func(ctx context.Context, _ *mcp.CallToolRequest, in projectUpdateIn) (*mcp.CallToolResult, error) {
		project, err := d.Store.UpdateProject(ctx, in.ID, agent.UpdateProjectRequest{
			TestimonialQuote: in.TestimonialQuote, TestimonialAuthor: in.TestimonialAuthor,
			MaintenanceStatus: in.MaintenanceStatus, IsFeatured: in.IsFeatured,
		})
		return jsonResult(project, err)
	})

	// -- Articles -----------------------------------------------------------
	type articleListIn struct {
		IncludeUnpublished bool `json:"includeUnpublished,omitempty"`
		Limit              int  `json:"limit,omitempty"`
		Offset             int  `json:"offset,omitempty"`
	}
	addTool(d, server, "article_list", "List articles. Set includeUnpublished for drafts.", func(ctx context.Context, _ *mcp.CallToolRequest, in articleListIn) (*mcp.CallToolResult, error) {
		articles, err := d.Store.ListArticles(ctx, in.IncludeUnpublished, orDefault(in.Limit, 50), in.Offset)
		return jsonResult(articles, err)
	})
	type articleCreateIn struct {
		Title   string `json:"title"`
		Slug    string `json:"slug"`
		Content string `json:"content"`
	}
	addTool(d, server, "article_create", "Create an article draft.", func(ctx context.Context, _ *mcp.CallToolRequest, in articleCreateIn) (*mcp.CallToolResult, error) {
		article, err := d.Store.CreateArticle(ctx, agent.CreateArticleRequest{
			Title: in.Title, Slug: in.Slug, Content: in.Content,
		})
		return jsonResult(article, err)
	})
	type articleUpdateIn struct {
		ID          int64   `json:"id"`
		Title       *string `json:"title,omitempty"`
		Content     *string `json:"content,omitempty"`
		IsPublished *bool   `json:"isPublished,omitempty"`
	}
	addTool(d, server, "article_update", "Update an article (title, slug, content, published).", func(ctx context.Context, _ *mcp.CallToolRequest, in articleUpdateIn) (*mcp.CallToolResult, error) {
		article, err := d.Store.UpdateArticle(ctx, in.ID, agent.UpdateArticleRequest{
			Title: in.Title, Content: in.Content, IsPublished: in.IsPublished,
		})
		return jsonResult(article, err)
	})

	// -- Comms --------------------------------------------------------------
	type emailSendIn struct {
		To      string `json:"to"`
		Subject string `json:"subject"`
		HTML    string `json:"html" jsonschema:"HTML email body"`
	}
	addTool(d, server, "email_send", "Send a client email (progress reports, decisions). Non-money only.", func(ctx context.Context, _ *mcp.CallToolRequest, in emailSendIn) (*mcp.CallToolResult, error) {
		if d.Notifier == nil {
			return errResult("email delivery is not configured"), nil
		}
		if err := d.Notifier.SendEmail(ctx, in.To, in.Subject, in.HTML); err != nil {
			return errResult(err.Error()), nil
		}
		return jsonResult(map[string]any{"to": in.To, "accepted": true}, nil)
	})

	return server
}

// auditDetail extracts a short, safe outcome string for the audit log:
// never arguments, never result bodies (PII/secret surface).
func auditDetail(res *mcp.CallToolResult, err error) string {
	if err != nil {
		return "error"
	}
	if res != nil && res.IsError {
		return "tool_error"
	}
	return "ok"
}

// toolOutputSchemas declares a lenient JSON Schema per tool. "Lenient"
// means additionalProperties everywhere and only the stable identity
// fields required — the schema documents the contract and lets hosts
// validate shape without pinning every field the store may grow.
// A tool with no entry panics at boot (same discipline as scopes/hints).
var toolOutputSchemas = map[string]string{
	"lead_list":        `{"type":"array","items":{"$ref":"#/$defs/lead"}}`,
	"lead_get":         `{"$ref":"#/$defs/lead"}`,
	"lead_update":      `{"$ref":"#/$defs/lead"}`,
	"order_list":       `{"type":"array","items":{"$ref":"#/$defs/order"}}`,
	"order_get":        `{"$ref":"#/$defs/order"}`,
	"order_milestones": `{"type":"array","items":{"$ref":"#/$defs/milestone"}}`,
	"milestone_create": `{"$ref":"#/$defs/milestone"}`,
	"milestone_update": `{"$ref":"#/$defs/milestone"}`,
	"note_create":      `{"$ref":"#/$defs/note"}`,
	"note_update":      `{"$ref":"#/$defs/note"}`,
	"activity_create":  `{"$ref":"#/$defs/activity"}`,
	"request_list":     `{"type":"array","items":{"$ref":"#/$defs/request"}}`,
	"request_get":      `{"$ref":"#/$defs/request"}`,
	"request_update":   `{"$ref":"#/$defs/request"}`,
	"project_list":     `{"type":"array","items":{"$ref":"#/$defs/project"}}`,
	"project_get":      `{"$ref":"#/$defs/project"}`,
	"project_update":   `{"$ref":"#/$defs/project"}`,
	"article_list":     `{"type":"array","items":{"$ref":"#/$defs/article"}}`,
	"article_create":   `{"$ref":"#/$defs/article"}`,
	"article_update":   `{"$ref":"#/$defs/article"}`,
	"email_send":       `{"type":"object","required":["to","accepted"],"properties":{"to":{"type":"string"},"accepted":{"type":"boolean"}},"additionalProperties":true}`,
}

// outputSchemaBundle wraps a per-tool schema with shared $defs so each
// tool's OutputSchema is self-contained.
const outputSchemaDefs = `"$defs":{"lead":{"type":"object","required":["id"],"properties":{"id":{"type":"integer"}},"additionalProperties":true},"order":{"type":"object","required":["id"],"properties":{"id":{"type":"string"}},"additionalProperties":true},"milestone":{"type":"object","required":["id"],"properties":{"id":{"type":"integer"}},"additionalProperties":true},"note":{"type":"object","required":["id"],"properties":{"id":{"type":"integer"}},"additionalProperties":true},"activity":{"type":"object","required":["id"],"properties":{"id":{"type":"integer"}},"additionalProperties":true},"request":{"type":"object","required":["id"],"properties":{"id":{"type":"integer"}},"additionalProperties":true},"project":{"type":"object","required":["id"],"properties":{"id":{"type":"integer"}},"additionalProperties":true},"article":{"type":"object","required":["id"],"properties":{"id":{"type":"integer"}},"additionalProperties":true}}`

func outputSchemaFor(name string) any {
	schema := toolOutputSchemas[name]
	if strings.HasPrefix(schema, `{"$ref"`) {
		return json.RawMessage(`{"$ref":` + schema[len(`{"$ref":`):len(schema)-1] + `,` + outputSchemaDefs + `}`)
	}
	if strings.HasPrefix(schema, `{"type":"array"`) {
		return json.RawMessage(schema[:len(schema)-1] + `,` + outputSchemaDefs + `}`)
	}
	return json.RawMessage(schema)
}

func addTool[In any](d Deps, server *mcp.Server, name, desc string, handler func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, error)) {
	required := agencyToolScopes[name]
	if len(required) == 0 {
		panic("mcpserver: tool has no scope policy: " + name)
	}
	hints, ok := toolHints[name]
	if !ok {
		panic("mcpserver: tool has no annotations: " + name)
	}
	outSchema, ok := toolOutputSchemas[name]
	if !ok || outSchema == "" {
		panic("mcpserver: tool has no output schema: " + name)
	}
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: desc, Annotations: &hints, OutputSchema: outputSchemaFor(name)},
		func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			actor, ok := agencyauth.ActorFrom(ctx)
			if !ok || actor.Type != "agent" || !agencyauth.HasAgentToolScopes(actor.Scopes, required) {
				return errResult("forbidden: api key missing tool scope " + strings.Join(required, ", ")), nil, nil
			}
			res, herr := handler(ctx, req, in)
			if d.Audit != nil {
				d.Audit(ctx, actor.APIKeyID, name, herr == nil && res != nil && !res.IsError, auditDetail(res, herr))
			}
			return res, nil, herr
		})
}

func orDefault(v, d int) int {
	if v <= 0 {
		return d
	}
	// Positive values are caller-controlled too. Never pass a million-row
	// LIMIT from an agent key straight into SQL.
	if v > 200 {
		return 200
	}
	return v
}

func jsonResult(v any, err error) (*mcp.CallToolResult, error) {
	if err != nil {
		return errResult(err.Error()), nil
	}
	raw, merr := json.Marshal(v)
	if merr != nil {
		return errResult(merr.Error()), nil
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
	}, nil
}

func errResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: "Error: " + msg}},
		IsError: true,
	}
}
