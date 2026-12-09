// Package mcpserver exposes the DFD agency operations as MCP tools.
//
// The tool surface mirrors the Stark dfd_bridge contract so external agents
// can use MCP instead of the HTTP bridge. All tools are non-money operations.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/davinakmalyasha/agents-proxy/internal/agency/agent"
	agencyauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/emailledger"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/revalidate"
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
// creates are additive; email_send reaches the open world (real mail).
// email_send is idempotent ONLY when the caller supplies idempotencyKey
// (the ledger then dedupes retries); without a key a retry sends a
// second copy, so its IdempotentHint stays unset.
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

// toolTitles gives every tool a human-readable display title (MCP
// display-name precedence: title > annotations.title > name). Kept in
// lockstep with scopes/hints/schemas — a new tool without one panics.
var toolTitles = map[string]string{
	"lead_list":        "List leads",
	"lead_get":         "Get lead",
	"lead_update":      "Update lead",
	"order_list":       "List orders",
	"order_get":        "Get order",
	"order_milestones": "List order milestones",
	"milestone_create": "Create milestone",
	"milestone_update": "Update milestone",
	"note_create":      "Create note",
	"note_update":      "Update note",
	"activity_create":  "Record activity",
	"request_list":     "List client requests",
	"request_get":      "Get client request",
	"request_update":   "Update client request",
	"project_list":     "List projects",
	"project_get":      "Get project",
	"project_update":   "Update project",
	"article_list":     "List articles",
	"article_create":   "Create article",
	"article_update":   "Update article",
	"email_send":       "Send email",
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
	// Pool is the agency_runtime pool backing the email ledger
	// (mcp_email_sends, migration 122). Nil Pool with a nil ledger
	// leaves email_send on the legacy direct-send path (no dedupe, no
	// cap) — only acceptable for no-DB tests/dev; the router always
	// wires the pool.
	Pool *pgxpool.Pool
	// EmailDailyCap bounds sent email per API key per UTC day:
	// >0 caps, 0 disables. The config layer defaults
	// MCP_EMAIL_DAILY_CAP to 100; wire it explicitly (the zero value
	// of an unwired Deps disables the cap).
	EmailDailyCap int
	// Revalidator busts the DFDWebsite frontend cache after successful
	// project/article mutations. Nil/disabled is a no-op.
	Revalidator *revalidate.Client
	// ledger overrides the Pool-backed email ledger (tests inject a
	// shared in-memory ledger; per-request Build() calls in prod are
	// backed by the shared Pool instead).
	ledger emailledger.Ledger
}

func (d Deps) emailLedger() emailledger.Ledger {
	if d.ledger != nil {
		return d.ledger
	}
	if d.Pool != nil {
		return &emailledger.PG{Pool: d.Pool}
	}
	return nil
}

// auditDetailHolder lets a tool handler override the audit outcome
// string for its call (e.g. email_cap) without double-auditing: addTool
// creates the holder, the handler sets it via setAuditDetail.
type auditDetailHolder struct{ detail string }

type auditDetailKey struct{}

func setAuditDetail(ctx context.Context, detail string) {
	if h, ok := ctx.Value(auditDetailKey{}).(*auditDetailHolder); ok && h != nil {
		h.detail = detail
	}
}

// serverInstructions is sent at initialize: scope of the surface, the
// non-money boundary, and discovery guidance a host/agent needs without
// a second round-trip.
const serverInstructions = `DFD Agency operations MCP (dfd-agency). Manage sales leads, client orders and production milestones, timeline notes/activities, client requests, portfolio projects/articles, and send client email (email_send, gated by the comms:send scope). All tools are non-money: payments, prices and invoices are intentionally NOT reachable here. Reads are idempotent; updates are idempotent; creates append new rows. Discover records with the *_list/*_get tools before mutating. tools/list only shows tools your key's scopes allow. email_send accepts an optional idempotencyKey (8-128 chars): retrying with the same key and payload does not resend. Errors are returned as tool errors with actionable messages.`

// Build creates the MCP server with every agency tool registered.
func Build(d Deps) *mcp.Server {
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	_ = logger
	server := mcp.NewServer(&mcp.Implementation{
		Name:        "dfd-agency",
		Title:       "DFD Agency",
		Description: "DFD Agency operations: leads, orders, milestones, client requests, portfolio and client email.",
		Version:     "1.2.0",
		WebsiteURL:  "https://dfdagency.vercel.app",
	}, &mcp.ServerOptions{
		Instructions: serverInstructions,
		Logger:       logger,
		// PageSize exceeds the tool count, so the post-pagination
		// list filter below is exact; cursor paging past this size
		// would still surface every allowed tool (short pages only).
		PageSize: 100,
		// Pin the protocol we actually serve and test against. The SDK
		// also speaks 2026-07-28 (discover/multi-round-trip); adopting it
		// is a deliberate, tested step — not a library accident. Legacy
		// initialize with an older version is answered with 2025-11-25
		// per SDK negotiation rules.
		SupportedProtocolVersions: []string{"2025-11-25", "2025-06-18"},
		// Stateless transport: no GET stream exists, so listChanged
		// notifications can never be delivered — advertise honestly.
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{ListChanged: false},
		},
	})
	// tools/list must only advertise tools the caller's key scopes
	// allow. go-sdk v1.9 has no ServerOptions list-tools handler hook
	// (checked ServerOptions/AddReceivingCustomMethod in the module
	// cache: listTools is a fixed method paginating the registry), so
	// filtering uses the SDK's supported receiving middleware — the
	// registry stays complete and addTool's call-time scope check
	// remains the authoritative enforcement (a direct call to a hidden
	// tool still returns the forbidden tool error and is audited).
	server.AddReceivingMiddleware(filterListToolsMiddleware)

	// -- Leads ------------------------------------------------------------
	type leadListIn struct {
		Status string `json:"status,omitempty" jsonschema:"optional status filter"`
		Limit  int    `json:"limit,omitempty" jsonschema:"max rows"`
		Offset int    `json:"offset,omitempty" jsonschema:"skip rows"`
	}
	addTool(d, server, "lead_list", "List sales leads, newest first. Optional status filter.", func(ctx context.Context, _ *mcp.CallToolRequest, in leadListIn) (*mcp.CallToolResult, error) {
		leads, err := d.Store.ListLeads(ctx, in.Status, orDefault(in.Limit, 50), clampOffset(in.Offset))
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
		orders, err := d.Store.ListOrders(ctx, in.Status, orDefault(in.Limit, 50), clampOffset(in.Offset))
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
		requests, err := d.Store.ListRequests(ctx, in.Status, orDefault(in.Limit, 50), clampOffset(in.Offset))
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
		projects, err := d.Store.ListProjects(ctx, orDefault(in.Limit, 50), clampOffset(in.Offset))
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
		// project_update cannot rename the slug, so the returned slug
		// is the only detail tag. Bust synchronously post-commit.
		if err == nil && project != nil {
			revalidate.Bust(ctx, d.Revalidator, logger, revalidate.TagProjects, revalidate.ProjectTag(project.Slug))
		}
		return jsonResult(project, err)
	})

	// -- Articles -----------------------------------------------------------
	type articleListIn struct {
		IncludeUnpublished bool `json:"includeUnpublished,omitempty"`
		Limit              int  `json:"limit,omitempty"`
		Offset             int  `json:"offset,omitempty"`
	}
	addTool(d, server, "article_list", "List articles. Set includeUnpublished for drafts.", func(ctx context.Context, _ *mcp.CallToolRequest, in articleListIn) (*mcp.CallToolResult, error) {
		articles, err := d.Store.ListArticles(ctx, in.IncludeUnpublished, orDefault(in.Limit, 50), clampOffset(in.Offset))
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
		if err == nil && article != nil {
			revalidate.Bust(ctx, d.Revalidator, logger, revalidate.TagArticles, revalidate.ArticleTag(article.Slug))
		}
		return jsonResult(article, err)
	})
	type articleUpdateIn struct {
		ID          int64   `json:"id"`
		Title       *string `json:"title,omitempty"`
		Slug        *string `json:"slug,omitempty"`
		Content     *string `json:"content,omitempty"`
		IsPublished *bool   `json:"isPublished,omitempty"`
	}
	addTool(d, server, "article_update", "Update an article (title, slug, content, published).", func(ctx context.Context, _ *mcp.CallToolRequest, in articleUpdateIn) (*mcp.CallToolResult, error) {
		// On a slug rename the old detail page must be busted too;
		// capture the old slug before the update.
		var oldSlug string
		if d.Revalidator.Enabled() && in.Slug != nil {
			if old, err := d.Store.GetArticle(ctx, in.ID); err == nil {
				oldSlug = old.Slug
			}
		}
		article, err := d.Store.UpdateArticle(ctx, in.ID, agent.UpdateArticleRequest{
			Title: in.Title, Slug: in.Slug, Content: in.Content, IsPublished: in.IsPublished,
		})
		if err == nil && article != nil {
			revalidate.Bust(ctx, d.Revalidator, logger, revalidate.TagArticles, revalidate.ArticleTag(article.Slug), revalidate.ArticleTag(oldSlug))
		}
		return jsonResult(article, err)
	})

	// -- Comms --------------------------------------------------------------
	type emailSendIn struct {
		To      string `json:"to"`
		Subject string `json:"subject"`
		HTML    string `json:"html" jsonschema:"HTML email body"`
		// IdempotencyKey dedupes retries: same key + same payload returns
		// duplicate:true without resending. Optional (legacy callers
		// send on every call); when present it must be 8-128 chars.
		IdempotencyKey string `json:"idempotencyKey,omitempty" jsonschema:"optional idempotency key (8-128 chars); retries with the same key and payload do not resend"`
	}
	addTool(d, server, "email_send", "Send a client email (progress reports, decisions). Non-money only. Optional idempotencyKey (8-128 chars) makes retries safe.", func(ctx context.Context, _ *mcp.CallToolRequest, in emailSendIn) (*mcp.CallToolResult, error) {
		return sendEmail(ctx, d, in.To, in.Subject, in.HTML, in.IdempotencyKey), nil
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

// filterListToolsMiddleware restricts tools/list results to the tools
// the caller's agent actor scopes allow (agencyToolScopes). The SDK
// paginates the full registry first (see Build), so filtering happens
// on the returned page; with PageSize above the tool count that is the
// whole list, and cursor paging over later pages loses nothing.
//
// This is discovery filtering only. The registry is intentionally NOT
// pruned per actor: call-time enforcement in addTool stays authoritative
// (including its forbidden audit) for hosts that call a hidden tool
// directly.
func filterListToolsMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if err != nil || method != "tools/list" {
			return res, err
		}
		list, ok := res.(*mcp.ListToolsResult)
		if !ok || list == nil {
			return res, nil
		}
		actor, hasActor := agencyauth.ActorFrom(ctx)
		list.Tools = filterToolsForScopes(list.Tools, actor, hasActor)
		return list, nil
	}
}

// filterToolsForScopes fails closed: no agent actor (should not happen
// post-auth) sees nothing, and a tool with no scope policy is dropped.
func filterToolsForScopes(tools []*mcp.Tool, actor agencyauth.Actor, hasActor bool) []*mcp.Tool {
	out := make([]*mcp.Tool, 0, len(tools))
	if !hasActor || actor.Type != "agent" {
		return out
	}
	for _, tl := range tools {
		if tl == nil {
			continue
		}
		required, ok := agencyToolScopes[tl.Name]
		if !ok {
			continue
		}
		if agencyauth.HasAgentToolScopes(actor.Scopes, required) {
			out = append(out, tl)
		}
	}
	return out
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
	title, ok := toolTitles[name]
	if !ok || title == "" {
		panic("mcpserver: tool has no title: " + name)
	}
	hints.Title = title
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: desc, Annotations: &hints, OutputSchema: outputSchemaFor(name)},
		func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			actor, ok := agencyauth.ActorFrom(ctx)
			if !ok || actor.Type != "agent" || !agencyauth.HasAgentToolScopes(actor.Scopes, required) {
				// Authorization probing by an under-scoped key is the
				// highest-signal audit event — record it too.
				if d.Audit != nil {
					d.Audit(ctx, actor.APIKeyID, name, false, "forbidden:"+strings.Join(required, ","))
				}
				return errResult("forbidden: api key missing tool scope " + strings.Join(required, ", ")), nil, nil
			}
			// Per-tool deadline: reads 15s, writes 30s, email 20s
			// (Resend client is 15s). Pool statement_timeout is the
			// backstop; ctx cancellation stops the wait promptly.
			timeout := toolTimeout(name)
			tctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			holder := &auditDetailHolder{}
			tctx = context.WithValue(tctx, auditDetailKey{}, holder)
			start := time.Now()
			res, herr := handler(tctx, req, in)
			if d.Audit != nil {
				// Detached write: a client disconnect right after a
				// successful write must not lose the audit row.
				actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				detail := auditDetail(res, herr)
				if holder.detail != "" {
					detail = holder.detail
				}
				d.Audit(actx, actor.APIKeyID, name, herr == nil && res != nil && !res.IsError, detail)
				acancel()
				_ = start
			}
			return res, nil, herr
		})
}

// toolTimeout bounds one tool execution. Reads are sub-second-to-2s in
// practice; the deadline exists to stop a pathological query/roow from
// holding the request (and the connection) open.
func toolTimeout(name string) time.Duration {
	switch name {
	case "email_send":
		return 20 * time.Second
	}
	if hints, ok := toolHints[name]; ok && hints.ReadOnlyHint {
		return 15 * time.Second
	}
	return 30 * time.Second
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

// clampOffset bounds caller offset: negative offsets are SQL errors,
// giant offsets are deep-scan abuse. Mirrors the REST pagination cap.
func clampOffset(v int) int {
	if v < 0 {
		return 0
	}
	if v > 1_000_000 {
		return 1_000_000
	}
	return v
}

// maxResultBytes caps a single tool result. List endpoints already
// paginate; this is the backstop so a pathological row (a huge article
// body, say) cannot blow a model's context or the response budget.
const maxResultBytes = 256 << 10

// sendEmail is the email_send handler body: validation, then (when a
// ledger is wired) reserve -> deliver outside the reserving transaction
// -> mark. Without a ledger (no-DB tests/dev) it is the legacy direct
// send. The Notifier returns only an error, so the ledger's message_id
// stays NULL — the interface is deliberately not widened for an id
// nobody surfaces today.
func sendEmail(ctx context.Context, d Deps, to, subject, html, idempotencyKey string) *mcp.CallToolResult {
	if msg := validateEmailSend(to, subject, html); msg != "" {
		return errResult(msg)
	}
	// Checked before reserving: a pending row must never be created for
	// a sender that cannot send (it would block retries for 2 minutes
	// and count nothing).
	if d.Notifier == nil {
		return errResult("email delivery is not configured")
	}
	idem := strings.TrimSpace(idempotencyKey)
	if idem != "" && !emailledger.ValidIdempotencyKey(idem) {
		return errResult("invalid argument: idempotencyKey must be 8-128 characters")
	}

	ledger := d.emailLedger()
	if ledger == nil {
		if err := d.Notifier.SendEmail(ctx, to, subject, html); err != nil {
			slog.WarnContext(ctx, "mcp email_send failed", "error", err)
			return errResult("email delivery failed")
		}
		return jsonResultValue(map[string]any{"to": to, "accepted": true})
	}

	actor, _ := agencyauth.ActorFrom(ctx)
	keyHash := emailledger.KeyHash(idem)
	if idem == "" {
		// Legacy no-key send: still ledger-recorded under a random key
		// hash so daily-cap counting works. Every call is a fresh row
		// (no dedupe) — the pre-idempotency behavior.
		randomHash, err := emailledger.RandomKeyHash()
		if err != nil {
			slog.WarnContext(ctx, "mcp email_send key hash failed", "error", err)
			return errResult("operation failed")
		}
		keyHash = randomHash
	}
	reservation, err := ledger.Reserve(ctx, emailledger.Request{
		APIKeyID:    actor.APIKeyID,
		KeyHash:     keyHash,
		PayloadHash: emailledger.PayloadHash(to, subject, html),
		Recipient:   strings.TrimSpace(to),
		DailyCap:    d.EmailDailyCap,
	})
	if err != nil {
		slog.WarnContext(ctx, "mcp email_send reservation failed", "error", err)
		return errResult("operation failed")
	}
	switch reservation.Outcome {
	case emailledger.OutcomeDuplicate:
		dupTo := reservation.Recipient
		if dupTo == "" {
			dupTo = to
		}
		return jsonResultValue(map[string]any{"to": dupTo, "accepted": true, "duplicate": true})
	case emailledger.OutcomeConflict:
		setAuditDetail(ctx, "email_conflict")
		return errResult("conflict: idempotency key already used with different payload")
	case emailledger.OutcomeInProgress:
		setAuditDetail(ctx, "email_in_progress")
		return errResult("send in progress, retry shortly")
	case emailledger.OutcomeCapExceeded:
		setAuditDetail(ctx, "email_cap")
		return errResult("daily email limit reached for this api key")
	case emailledger.OutcomeReserved:
		// fall through to the send below
	default:
		slog.WarnContext(ctx, "mcp email_send unknown reservation outcome", "outcome", reservation.Outcome.String())
		return errResult("operation failed")
	}

	// Marking uses a detached context: losing the sent/failed stamp to a
	// client disconnect would turn a delivered mail into a reclaimable
	// pending row (duplicate on retry).
	mark := func(status string) {
		mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := ledger.Mark(mctx, reservation.ID, status); err != nil {
			slog.Warn("mcp email ledger mark failed", "status", status, "error", err)
		}
	}
	if err := d.Notifier.SendEmail(ctx, to, subject, html); err != nil {
		mark(emailledger.StatusFailed)
		slog.WarnContext(ctx, "mcp email_send failed", "error", err)
		return errResult("email delivery failed")
	}
	// The mail is away: a failed Mark is logged (mark does that) but
	// must not report failure — that would invite a resending retry.
	mark(emailledger.StatusSent)
	return jsonResultValue(map[string]any{"to": to, "accepted": true})
}

// jsonResultValue is jsonResult for values already known to be valid
// (no store error path).
func jsonResultValue(v any) *mcp.CallToolResult {
	res, _ := jsonResult(v, nil)
	return res
}

// validateEmailSend mirrors the REST /agent/email/send checks plus
// length caps, so MCP cannot mail unbounded bodies through Resend.
func validateEmailSend(to, subject, html string) string {
	to = strings.TrimSpace(to)
	if to == "" || !strings.Contains(to, "@") || len(to) > 320 {
		return "invalid argument: to must be a valid email address"
	}
	if strings.TrimSpace(subject) == "" || len(subject) > 200 {
		return "invalid argument: subject is required (max 200 chars)"
	}
	if strings.TrimSpace(html) == "" || len(html) > 100_000 {
		return "invalid argument: html is required (max 100000 chars)"
	}
	return ""
}

// sanitizeToolError maps store errors to stable client text. Raw pgx
// errors leak SQLSTATEs, constraint and table names — the REST plane
// already refuses this; MCP must too. Detail stays in server logs.
func sanitizeToolError(err error) string {
	if errors.Is(err, pgx.ErrNoRows) {
		return "not found: no record matches the given id"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "violates unique constraint"),
		strings.Contains(msg, "violates check constraint"),
		strings.Contains(msg, "violates foreign key constraint"):
		return "invalid argument: the change conflicts with existing data"
	case strings.Contains(msg, "invalid input syntax for type uuid"),
		strings.Contains(msg, "invalid input syntax for type bigint"):
		return "invalid argument: malformed id"
	case strings.Contains(msg, "duplicate key"):
		return "invalid argument: the change conflicts with existing data"
	default:
		return "operation failed"
	}
}

func jsonResult(v any, err error) (*mcp.CallToolResult, error) {
	if err != nil {
		slog.Warn("mcp tool failed", "error", err)
		return errResult(sanitizeToolError(err)), nil
	}
	raw, merr := json.Marshal(v)
	if merr != nil {
		return errResult(merr.Error()), nil
	}
	truncated := false
	if len(raw) > maxResultBytes {
		raw = raw[:maxResultBytes]
		truncated = true
	}
	res := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
	}
	// Structured content mirrors the text payload for hosts that read
	// structuredContent; the text copy keeps older hosts working.
	// A truncated payload is NOT valid JSON — only attach structured
	// content when complete.
	if !truncated {
		var structured any
		if jerr := json.Unmarshal(raw, &structured); jerr == nil {
			res.StructuredContent = structured
		}
	}
	return res, nil
}

func errResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: "Error: " + msg}},
		IsError: true,
	}
}
