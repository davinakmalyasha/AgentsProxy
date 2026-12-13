# Projects

One folder per client project. A project and a tenant are the same identity:
`projects/<slug>/`'s directory name and `project.json`'s `slug` are both
`clients.tenant_id`; the loader rejects a mismatch.

```text
projects/<slug>/
  project.json          identity, schema, feature/agent settings
  migrations/           project-owned SQL, applied in the project schema
  backend/              project HTTP features (Go)
    <feature>/
  agent/
    agent.md            persona + house rules
    skills/*.md         procedures, injected whole
    mcp.json            external MCP servers
    tools/*.go          project-specific tools only
```

Rules:

- **No shared business code.** A project owns its handlers, tables, skills,
  and tools. Platform packages under `internal/` are primitives (auth, DB,
  RLS, router, agent loop, MCP client), not client business logic.
- **New projects get their own schema.** Set `"schema": "project_<slug>"` (replace `-` with `_`) in
  `project.json` and put tables in `migrations/`. The schema must match
  `^project_[a-z0-9_]{1,55}$`; `public` and platform schemas such as `auth`
  or `private` are rejected by config, the admin API, and the database.
  A partial unique index on `clients.db_schema` allows exactly one client per
  project schema; admin provisioning turns the race into a 409 and
  `migrate check` verifies the index. The runtime sets `search_path` from
  `clients.db_schema`.
- **Centrum is a normal project now.** Its business tables live in
  `project_centrum` (moved by its `0001` project migration), and its frontend
  uses `/v1/p/centrum/...`. Project features are registered only in the
  project registry, so no project tenant creates a `/v1/{vertical}` alias.
  Every project, including Centrum, uses its own schema; `public` is
  platform-only.
- **`features` is the project's default entitlement.** List the feature names
  a new tenant should start with (including `records`). Admin/provision use the
  list as the default `clients.features` for a new tenant; every name must also
  be registered in code. A tenant may later run a subset. `migrate check`
  verifies the client's vertical and that every enabled feature is known and
  allowed, so a name cannot drift into a different meaning.
- **`auto_grant` defaults to true.** New projects get the blanket
  `app_runtime` DML grant after migrations. Centrum sets it false so a future
  table does not silently gain runtime DML; each grant is deliberate.
- **Staff auth is split.** The platform owns `public.staff_sessions`, token
  generation, password hashing, and the `/v1/auth` route shell. A project
  that needs staff login adds `backend/auth/` and registers an
  `authapi.Provider`; Centrum's provider reads `sports_users` with
  `Authenticate`/`Profile`/`Register` inside `tenantdb.WithActiveTx`
  and the `ProfileInSchema` fast path (`WithTxSchema`, schema from the
  session resolver) for per-request loads, so RLS and the tenant
  schema apply. Platform
  packages must not name a project user table.
- **Every test tenant gets its own cloned schema.** Feature tests clone
  tables, FKs, triggers, RLS, policies, and grants from the project's own
  source schema via the generic `internal/dbtest` mechanism. Centrum's
  `backend/testutil` wrapper is Centrum-specific — it hardcodes
  `SourceSchema="project_centrum"` and seeds `sports_users` — so a new
  project writes its own `backend/testutil` with its own source schema and
  user table (do not import Centrum's). A test must not query the source
  schema directly. Centrum's own testutil also provides
  `SeedStaffSession` — that helper is Centrum-only (there is no
  platform fixture of that name, `public.staff_sessions` is the only
  platform table involved), so a new project reimplements it in its
  own testutil: write the user into the clone and the session into
  `public.staff_sessions`.
- **New project APIs are mounted at `/v1/p/<slug>/...`.** Two projects may
  both own a feature named `bookings` without colliding.
- **Add a project folder, then run `go generate ./...`.** The generated
  `internal/projectsgen/projects_gen.go` (written by `cmd/genprojects`, the
  canonical command is `go run ./cmd/genprojects`) carries the blank
  imports; do not edit it by hand.
- **Agent work is configuration first.** A new project normally adds
  `agent.md`, skills, `mcp.json`, and a tool allow-list. Write a Go tool only
  when the project needs an action no platform tool or MCP server provides.
- **`agent.model` is optional.** It overrides the platform model for this
  project's ADK agent only. Leave it unset to share the default provider
  client. The raw `/v1/chat` endpoint keeps its own allowlist.
- **MCP servers are opt-in and staff-only by default.** `agent/mcp.json`
  lists external HTTP endpoints. `tools` is a remote allow-list (empty means
  all). `roles` defaults to `owner` + `pegawai`; adding `client` or `anon` is
  a deliberate decision to expose external actions to that tier. Header
  values may use `${ENV_VAR}` and are resolved at connection time, so tokens
  do not belong in `project.json`.
- **Every project table carries `tenant_id` and `ENABLE+FORCE RLS`.** The
  schema is the physical boundary; RLS is the second lock. `migrate check`
  fails if any table in a project schema is missing either flag.
- **Records is the core feature.** The project router mounts `/records`
  unconditionally, so every project schema must have `tenant_records` with
  the same tenant policy (see Centrum's `0002_tenant_records.sql`). If a
  project truly should not expose records, change the router contract first;
  don't leave the route pointing at a missing table.

Example `agent/mcp.json`:

```json
{
  "servers": [
    {
      "name": "weather",
      "url": "https://mcp.example.com/mcp",
      "tools": ["forecast"],
      "roles": ["owner", "pegawai"],
      "headers": { "Authorization": "Bearer ${WEATHER_MCP_TOKEN}" }
    }
  ]
}
```

The agent sees remote tools as `mcp_<server>_<tool>` (for example
`mcp_weather_forecast`), so they cannot collide with native tool names. A
server that is down is logged and skipped; native tools keep working, and the
connection is retried after 30 seconds. Results are capped at 16 KB and calls
time out at 15 seconds.

## Removing or renaming a project

Decommission is deliberate and never part of `migrate apply`:

1. Export the project schema (`pg_dump --schema=project_<slug>`) and keep it
   with the client's records.
2. Pause the client (`PATCH /v1/admin/clients/{id} {"status":"paused"}`) and
   remove its frontend origins; stop the frontend.
3. Delete the `clients` row. Its `tenant_id` rows cascade in platform and
   project tables.
4. Drop the project schema manually (`DROP SCHEMA project_<slug> CASCADE`)
   only after the export is verified.
5. Remove `projects/<slug>/`, run `go generate ./...`, and delete the
   frontend/DNS entries.
6. Run `go run ./cmd/migrate check`; it fails if a client or ledger row still
   points at a schema with no project folder.

Renaming a project is a migration, not a folder rename: the ledger records
the schema each version ran in, and `migrate apply` refuses a schema change
without a deliberate export/move procedure.

## Adding a project

1. Create `projects/<slug>/project.json` with a unique slug and
   `"schema": "project_<slug>"` (replace `-` with `_`).
2. Add `migrations/0001_init.sql`. Create the tables this project needs,
   including `tenant_records` for the always-on records surface. Enable RLS,
   add `FORCE ROW LEVEL SECURITY`, and add a `tenant_id` policy on every
   table. The migration ledger records the schema, so changing
   `project.json` after the first apply is a deliberate migration procedure,
   not a config edit.
3. Add `backend/<feature>/` packages. Register them with
   `features.RegisterProject("<slug>", "<vertical>", ...)`. Mark
   `PublicRead: true` only on GET routes that are safe for the landing page
   (facilities, pricing, availability). Note the trap — anonymous landing
   reads need ALL of: (a) the feature's `Name` (which is also the mount
   segment under `/v1/p/<slug>/`) is literally `availability`,
   `facilities`, or `pricing`; (b) `PublicRead: true` on a GET route;
   (c) the feature in the tenant entitlement; and (d) a resolvable,
   active tenant. The identity middleware mints a public identity only
   when (a) matches (no client token / stale session supplied), and the
   gate then also requires (b)+(c). The reverse trap is real too: a
   feature named `facilities` with `PublicRead: false` still gets a
   public identity minted and then 403s at the gate. Name landing
   features accordingly.
4. Add `agent/agent.md`, `agent/skills/*.md`, `agent/mcp.json`, and optional
   `agent/tools/*.go`.
5. Run `go generate ./...` and commit the generated imports.
6. Apply the migrations as a deploy step. Production uses the `db-migrate`
   workflow; a local/staging database may use `go run ./cmd/migrate apply`.
   It creates the project schema and applies `migrations/` before any client
   row exists.
7. Provision the client and first owner. The **server must already be
   running** (provision calls the admin HTTP API) and migrations must be
   applied first (step 6) — for project tenants provisioning then
   refuses with 409 if the schema/ledger is not ready (platform
   tenants have no such check); `--dry-run` validates locally without
   a running server, and `AGENTS_PROXY_URL`/`ADMIN_API_KEY` also have
   `--url`/`--key` flag equivalents:
   `AGENTS_PROXY_URL=http://localhost:8080 ADMIN_API_KEY=... go run ./cmd/provision --slug <slug> --name "<name>" --owner-email <email> --generate-owner-password`
   (or `--owner-password-stdin`; exactly one of the two is required with
   `--owner-email`, and plain-HTTP non-loopback admin URLs are refused).
   The command validates `project.json`, requires the schema/ledger to be
   ready, prints the client token once, and pauses the client if owner
   seeding fails. It does not apply DDL by default; `--migrate` is a
   local/staging convenience only and is refused in production.
   `go run ./cmd/tenant create` is the lower-level path. A platform tenant
   with no folder uses `--platform` and schema `public` (no `--owner-email`:
   platform tenants have no project staff provider).
8. Run `go run ./cmd/migrate check`. It reconciles the folder, schema, ledger,
   `clients.vertical`, `clients.features`, and the compiled feature registry.
9. Deploy the frontend with its own `NEXT_PUBLIC_TENANT_ID` and the new
   `/v1/p/<slug>/...` base.

### Known traps for the next project

- **Historical comments in applied migrations are superseded — never edit
  them.** Checksums are ledger-enforced; e.g. Centrum's `0001` comment about
  a legacy `/v1/sports/*` surface describes the pre-consolidation era. Fix
  knowledge here or in `RUNBOOK.md`, never in an applied `.sql` file.
- **Adding a feature to a `strict_features` tenant touches every layer:**
  register the feature, add it to `project.json`, add a *new* migration if
  it needs tables, regenerate imports, apply migrations — **and** PATCH the
  tenant's `clients.features` to include it. Forgetting the PATCH
  fences the tenant at next boot (`entitlement.go` strict check →
  quarantine): `RequireTenantHealthy` then 503s *everything* for that
  tenant, records included — `migrate check` exists to catch this
  before deploy. (The softer records-OK / gated-features-403 shape is
  the *non-strict* mode, where records stay mounted unconditionally.)
- **Declarative changes need a rebuild.** `project.json`, `agent.md`,
  skills, and `mcp.json` are read from the embedded FS at build time.
  A tenant reload re-reads the *embedded* copy (revalidating
  entitlement/quarantine and hot-swapping ADK config), but it can
  never see on-disk edits — rebuild + redeploy to change them.
