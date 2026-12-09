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
is independent). Protocol pinned to **2025-11-25** (2025-06-18 negotiation
also answered) via `github.com/modelcontextprotocol/go-sdk` v1.9. Server
identity at `initialize`: name `dfd-agency`, title "DFD Agency", version
below, with server instructions describing the non-money boundary.

**Authentication model (honest boundary):** this is a *private* MCP server
using scoped API keys — not an OAuth 2.1 resource server. 401/403 responses
carry an RFC 6750 `WWW-Authenticate: Bearer scope="…"` challenge, but there
is deliberately **no** RFC 9728 protected-resource metadata and no
`resource_metadata` parameter, because no authorization server exists to
point at. OAuth-only connector directories therefore cannot auto-connect;
header-capable hosts (the documented setup below) work today. Adopting a
real OAuth AS (discovery + PRM + audience-validated tokens) is a separate,
deliberate programme — see "Versioning & changelog".

Not supported (by design, stateless): sampling, elicitation, roots, and
server→client requests of any kind. The SDK requires `Accept` to include
both `application/json` and `text/event-stream`.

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

**Tool discovery is filtered by the same scopes:** `tools/list` returns
only the tools your key may call (e.g. a reader key sees only the
read-only tools; a key without `comms:send` never sees `email_send`).
A request with no authenticated agent actor lists nothing. Filtering
is discovery only — the server registry still holds every tool and
call-time enforcement above remains authoritative, so calling a hidden
tool directly still returns the forbidden tool error and is audited.
(SDK note: go-sdk v1.9 exposes no list-tools handler hook, so filtering
runs in receiving middleware over the paginated registry result; with
the page size above the tool count this is exact.)

Recommended keys:

- **Reader key** — `agent:read` only. Safe to hand to reporting agents.
- **Operator key** — `agent:read` + `agent:write`. Day-to-day operations.
- **Comms key** — operator scopes + `comms:send`, used only by the
  component that sends client email.

## Tools (v1.2.0)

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
| `email_send` | write + comms:send | openWorld | send client email via Resend; optional `idempotencyKey` (below) |

Hints follow the MCP `ToolAnnotations` convention: `readOnlyHint`,
`destructiveHint: false` on every tool (nothing here deletes), 
`idempotentHint` on updates, `openWorldHint` only on `email_send`
(it reaches real mailboxes). Agent hosts should auto-approve readOnly
tools and gate writes per their own policy — the server enforces scopes
regardless. (`email_send` advertises no `idempotentHint`: it is only
idempotent when the caller supplies `idempotencyKey`.)

Every tool also declares an **output schema** (lenient: identity fields
required, `additionalProperties: true`) and every success returns
`structuredContent` mirroring the text JSON payload, as the protocol
requires when an output schema is present. Results are byte-capped
(256 KiB, truncated text-only with no structured mirror) so one call
cannot blow a context window. Errors are sanitized to stable client
text (`not found`, `invalid argument`, `operation failed`) — raw SQL
errors never reach the model; detail stays in server logs.

Every call — including scope-forbidden ones — is written to `audit_logs`
(`mcp.tool_ok` / `mcp.tool_denied`, key id + tool + outcome; never
arguments or bodies), written with a detached context so a client
disconnect cannot lose the row. Per-tool deadlines: reads 15s, writes
30s, email 20s. Rate limiting is **per API key** (60/min) inside the
guard, plus a per-IP pre-auth bucket (60/min) that bounds key probing.

### Email idempotency and daily cap

`email_send` accepts an optional `idempotencyKey` (8–128 characters).
Sends are ledgered in `mcp_email_sends` (migration 122) under the
SHA-256 of your key plus a payload hash of the normalized
to/subject/html, reserved under a database advisory lock before
anything is delivered:

- Same key + same payload after a successful send → returns
  `{"to": …, "accepted": true, "duplicate": true}` **without sending
  again** (and without consuming daily cap).
- Same key + different payload → tool error
  `conflict: idempotency key already used with different payload`.
- Same key while an identical send is still in flight (pending row
  under 2 minutes old) → `send in progress, retry shortly`. A stale
  pending row, or a failed row, is reclaimable by the retry.
- No key → legacy behavior (every call sends), still ledger-recorded
  under a server-generated random key hash so cap counting works.

Daily cap: `MCP_EMAIL_DAILY_CAP` env var (default **100** sent emails
per API key per UTC day) applies to both this tool and REST
`POST /agent/email/send`. `0` disables the cap (production boot warns
when explicitly set to 0); an invalid value falls back to 100 with a
boot warning. At/over the cap the tool returns
`daily email limit reached for this api key` and the call is audited
denied with detail `email_cap`. Provider message ids are not stored
(`message_id` is null): the notifier surfaces only success/failure.

The REST twin accepts the same key as an `Idempotency-Key` header:
duplicate → 200 with `duplicate: true`; conflict/in-progress → 409;
cap → 429.

Deprecation convention: a tool slated for removal is announced in its
description + these docs at least one minor version ahead, keeps
responding during the window, and is removed only in a major bump.
Usage during the window is visible in `audit_logs` (`mcp.tool_ok`).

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

Server identity: `dfd-agency`, version `1.2.0` (asserted by the
conformance test against the negotiated protocol too). Additive
tools/hints are minor changes; removing or re-scoping a tool is a major
change and will bump the version. Scope-policy changes are security
changes: they are reviewed like auth code.

Changelog:
- **1.2.0** — `tools/list` filtered to the caller's key scopes
  (discovery only; call-time enforcement unchanged); `email_send`
  optional `idempotencyKey` backed by the `mcp_email_sends` ledger
  (duplicate/conflict/in-progress semantics above); per-key daily
  email cap via `MCP_EMAIL_DAILY_CAP` (default 100, 0 disables),
  shared with REST `POST /agent/email/send` (`Idempotency-Key`
  header). Tool list and scopes unchanged from 1.1.0.
- **1.1.0** — output schemas declared *and* returned as
  `structuredContent`; protocol pinned to 2025-11-25; initialize
  instructions/titles; sanitized tool errors; per-key rate limits;
  per-tool deadlines; forbidden calls audited; `WWW-Authenticate`
  scope challenges. Tool list and scopes unchanged from 1.0.0.
- **1.0.0** — initial surface: 21 non-money tools, per-tool scopes,
  annotations, call auditing.

## Failure semantics

- Missing scope → tool error `forbidden: api key missing tool scope …`
  (and an HTTP 403 `insufficient_scope`-style challenge is NOT used:
  with static keys the tool error is the self-correction channel)
- Too-short/long `idempotencyKey` → `invalid argument: idempotencyKey
  must be 8-128 characters`
- Idempotency key reused with a different payload → `conflict:
  idempotency key already used with different payload`
- Identical send still in flight → `send in progress, retry shortly`
- Daily cap reached → `daily email limit reached for this api key`
  (audited denied, detail `email_cap`)
- Missing/invalid key → HTTP 401 with `WWW-Authenticate: Bearer scope="agent:read"`
- Email unconfigured on the server → `email delivery is not configured`
  (honest failure; nothing is queued or faked)
- Store failures → sanitized tool errors (`not found` /
  `invalid argument` / `operation failed`); raw DB errors stay in logs
- Unknown tool / bad args → standard MCP/SDK errors

There is deliberately **no** WhatsApp tool: WhatsApp automation was
retired (see RUNBOOK §9). Manual `wa.me` links remain a human affordance
in the web UI only.
