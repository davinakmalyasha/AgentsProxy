# MCP connection contract — dfd-agency server

The agency plane exposes a remote, stateless MCP (Model Context Protocol)
server that any modular agent host can connect to — whether that host is a
personal agent framework, an IDE agent, or a custom runner. This document
is the contract: it is deliberately host-agnostic, so a future
personal-agent system plugs in with zero changes on this side.

## Endpoint

```
POST https://agents-proxy-nine.vercel.app/mcp
```

Streamable HTTP transport, **stateless** (no session pinning; every request
is independent). Protocol version: MCP 2025-03-26 via
`github.com/modelcontextprotocol/go-sdk` v1.9.

## Authentication

Bearer API key with the `agent` scope, in the `Authorization` header:

```
Authorization: Bearer dfd_agent_<secret>
```

Keys are created by a SUPERADMIN in the DFD admin (`/api/v1/api-keys`),
are SHA-256-hashed at rest, expire (default 90 days, max 365), support
optional CIDR allowlists, and are revocable/rotatable. **Plaintext is
shown once** at creation/rotation — store it in your host's secret store.

Never commit a key to a repo or embed it in a shipped client. Treat it
like a database password.

## Scopes

Two independent requirements gate every tool (both must pass):

| Requirement | Meaning |
|---|---|
| `agent:read` | read-only tools (lists/gets) |
| `agent:write` | mutating tools (creates/updates) |
| `comms:send` | additionally required for `email_send` |

The legacy `agent` scope counts as read+write but **not** `comms:send`.
Wildcards (`*`) are rejected. A tool call without the required scope
returns a tool error naming the missing scope; it never executes.

Recommended keys:

- **Reader key** — `agent:read` only. Safe to hand to reporting agents.
- **Operator key** — `agent:read` + `agent:write`. Day-to-day operations.
- **Comms key** — operator scopes + `comms:send`, used only by the
  component that sends client email.

## Tools (v1.1.0)

All tools are **non-money operations**: the MCP surface can manage leads,
orders, milestones, notes, requests, portfolio projects and articles, and
send client email — it cannot move money, change prices, or touch
payments. Monetary actions stay in the human admin UI by design.

| Tool | Scope | Hints | Effect |
|---|---|---|---|
| `lead_list` | read | readOnly | list leads, optional status filter |
| `lead_get` | read | readOnly | one lead by id |
| `lead_update` | write | idempotent | update lead fields/status |
| `order_list` | read | readOnly | list orders, optional status filter |
| `order_get` | read | readOnly | one order (lead+package context) |
| `order_milestones` | read | readOnly | milestones of an order |
| `milestone_create` | write | additive | create milestone |
| `milestone_update` | write | idempotent | update milestone |
| `note_create` | write | additive | timeline note (public/client flags) |
| `note_update` | write | idempotent | edit note |
| `activity_create` | write | additive | immutable timeline event |
| `request_list` | read | readOnly | client requests |
| `request_get` | read | readOnly | one request |
| `request_update` | write | idempotent | decide/annotate a request |
| `project_list` | read | readOnly | portfolio projects |
| `project_get` | read | readOnly | one project |
| `project_update` | write | idempotent | testimonial/featured/maintenance |
| `article_list` | read | readOnly | articles (includeUnpublished for drafts) |
| `article_create` | write | additive | create article draft |
| `article_update` | write | idempotent | update article |
| `email_send` | write + comms:send | openWorld | send client email via Resend |

Hints follow the MCP `ToolAnnotations` convention: `readOnlyHint`,
`destructiveHint: false` on every tool (nothing here deletes), 
`idempotentHint` on updates, `openWorldHint` only on `email_send`
(it reaches real mailboxes). Agent hosts should auto-approve readOnly
tools and gate writes per their own policy — the server enforces scopes
regardless.

Every tool also declares an **output schema** (lenient: identity fields
required, `additionalProperties: true`) so hosts can validate result
shape. v1.1.0 added output schemas + call auditing; the tool list and
scopes are unchanged from v1.0.0.

Every authorized call is written to `audit_logs`
(`mcp.tool_ok` / `mcp.tool_denied`, key id + tool + outcome; never
arguments or bodies).

## Host configuration examples (generic)

Any MCP host that supports remote streamable HTTP works. Shapes:

```json
{
  "mcpServers": {
    "dfd-agency": {
      "type": "streamable-http",
      "url": "https://agents-proxy-nine.vercel.app/mcp",
      "headers": { "Authorization": "Bearer dfd_agent_…" }
    }
  }
}
```

Claude Code / mcp-remote style:

```bash
claude mcp add --transport http dfd-agency \
  https://agents-proxy-nine.vercel.app/mcp \
  --header "Authorization: Bearer dfd_agent_…"
```

## Versioning

Server identity: `dfd-agency`, version `1.0.0`. Additive tools/hints are
minor changes; removing or re-scoping a tool is a major change and will
bump the version. Scope-policy changes are security changes: they are
reviewed like auth code.

## Failure semantics

- Missing scope → tool error `forbidden: api key missing tool scope …`
- Email unconfigured on the server → `email delivery is not configured`
  (honest failure; nothing is queued or faked)
- Unknown tool / bad args → standard MCP/SDK errors

There is deliberately **no** WhatsApp tool: WhatsApp automation was
retired (see RUNBOOK §9). Manual `wa.me` links remain a human affordance
in the web UI only.
