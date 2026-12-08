# Security Policy

## Supported Versions

Only the current `main` branch is supported. Security fixes land on `main`
and are deployed through the gated deploy workflow (`db-migrate` →
staged deploy → smoke → promote). There are no maintained release branches.

## Reporting a Vulnerability

**Do not open a public issue for a suspected vulnerability.**

Use one of these private channels:

- GitHub **Private vulnerability reporting**: repository
  `Security` tab → `Report a vulnerability` (preferred — creates a private
  advisory with a CVE request flow).
- If that is unavailable, contact the maintainer privately through the
  contact listed in `README.md` / `RUNBOOK.md`.

Include:

- affected endpoint, commit SHA, and how to reproduce;
- what an attacker can read, write, or bypass (RLS boundary, tenant
  isolation, auth, rate limit, SSRF, injection);
- whether production data or credentials are at risk.

You will get an acknowledgement within 72 hours. Fixes ship through the
normal gate; coordinated disclosure timing can be arranged for severe
issues.

## Scope and Rules of Engagement

- **In scope:** this repository's code and its default configuration,
  tenant-isolation and auth boundaries, RLS policies, session handling,
  rate limiting, and CI supply-chain configuration.
- **Out of scope / do not do:**
  - load testing, brute force, or credential stuffing against the
    production deployment;
  - accessing, modifying, or exfiltrating real tenant or customer data;
  - social engineering, phishing, or physical attacks;
  - testing third-party services (Supabase, Vercel, Upstash, Resend) —
    report those to the respective vendor.

Rate limits and abuse guards are intentional; tripping them during testing
is expected. Stop and report if you reach real user data.

## What to Expect After a Report

1. Triage and severity assessment (CVSS-style, plus tenant-isolation impact).
2. Fix on a private branch, full test suite, then merge through the gate.
3. Production deploy with verification (`/healthz`, smoke); quarantine or
   key rotation if credentials were exposed.
4. Public advisory only after the fix is live, unless you request otherwise.

## Hardening Already in Place

- All secrets live in GitHub Actions secrets / Vercel environment variables,
  never in the repo. `.env`, `.env.staging`, and `.env.test` are gitignored
  and have never been committed (only `*.example` files are tracked).
- Fork pull requests do not receive Actions secrets; production deploys run
  only from `main` through the gated workflow.
- `gitleaks` and `govulncheck` run on every PR; dependencies are SHA-pinned
  with Dependabot coverage.

### Tenant and data boundaries (migration 099+)

- Every tenant transaction re-checks `clients.status` in the same round trip
  that sets `app.tenant_id`/`search_path`. A paused tenant fails closed even
  when an identity cache is stale.
- The client/entitlement cache TTL is 60 seconds (was 15 minutes); admin
  writes evict the shared Redis entry immediately.
- `app_runtime` cannot DELETE/TRUNCATE the tenant registry, UPDATE/DELETE
  the usage ledger, or SELECT `clients` directly. Registry resolution goes
  through `private.client_by_token` / `private.tenant_lookup`, owned by the
  NOLOGIN `registry_reader` role. `anon`/`authenticated`/`service_role` hold
  no public-schema grants.
- `usage` has non-negative CHECK constraints on input/output tokens and cost.
- `admin_audit_log` is append-only: UPDATE may only fill in status/duration,
  DELETE is restricted to `postgres` or the `maintenance_owner` definer.
  `auth_audit_log` records login outcomes with `sha256(tenant \x00 email)`,
  never a raw address. Migration 100 repairs the 099 grant/revoke ordering,
  so the runtime role can append but still cannot read the ledger.
- Google-only client accounts have `password_login_enabled=false`; the JIT
  placeholder hash is random and cannot be derived from the username. The
  agency dashboard is SUPERADMIN-only.
- Client-portal order access is bound to `orders.user_id` for a CLIENT; a
  phone-number lead claim no longer grants access to historical orders.
- API/chat quota reservations fail closed during a Redis outage, and the
  reservation-to-actual transition is atomic. A provider call interrupted
  after dispatch retains its reservation.

### Network and SSRF

- Webhooks and MCP endpoints are validated and dialed through
  `internal/netguard`: HTTPS only (loopback HTTP in development), no
  credentials in the URL, no redirects, and private/loopback/link-local/
  metadata addresses rejected at connect time. Edge push drivers use a strict
  hostname allowlist plus redirect rejection inside the Deno runtime.
- Edge functions require `DELIVERY_AUTH_TOKEN` as a Bearer secret; the
  `delivery_auth_token` Vault secret must be set before deploying.
- Redis must be `rediss://` with a password outside development; boot fails
  otherwise. Production must set `TRUSTED_PROXY_MODE=overwrite` or `append`
  explicitly. Vercel trusts its edge headers; non-Vercel deployments must list
  their real proxy CIDRs. `PUBLIC_API_HOST` pins direct-origin HTTPS redirects.
- Reports and PDFs use a sanitized `Content-Disposition`; report files on
  local disk are 0600 in a 0700 tree. Download tickets are one-time, expire
  after 10 minutes, carry a token-hash JTI, and send `no-referrer`/`noindex`.

### Sessions and throttles

- Agency sessions: JWTs up to 90 days (`JWT_TTL_HOURS`, production 2160) with
  an immutable 90-day absolute `session_started_at` ceiling;
  issuer/expiry verified. Sliding refresh preserves that start and
  no longer resets the cap. Staff sessions (`authapi`) are 7 days.
- Redis outages degrade general rate limiting and login throttling to a
  bounded per-process LRU bucket. Agency hour-window intake/login throttles and
  quota admission fail closed. Quota reservations remain authoritative in
  PostgreSQL.
- The `ADMIN_API_KEY` gate has a dedicated 10/min bucket, constant-time
  hashed comparison, and logs denied attempts.

### Runtime role split (migrations 101–111)

- `cmd/server` never serves requests on `DATABASE_ADMIN_URL`. It opens that
  credential only for an optional boot migration, then closes it.
- `PLATFORM_DATABASE_URL` uses `platform_admin` (NOBYPASSRLS) for `/v1/admin`,
  tenant health, report-worker RPCs, approval decisions, and maintenance.
- `AGENCY_DATABASE_URL` uses `agency_runtime` (NOBYPASSRLS) for `/api/v1`,
  `/api/agent` and `/mcp`; 082 keeps those tables away from `app_runtime`.
- `AUTH_DATABASE_URL` uses `auth_runtime` (NOBYPASSRLS) for staff sessions and
  MFA. `app_runtime` cannot execute MFA mutation definers.
- Cross-tenant report, reminder, notification, approval, and MFA storage work
  runs through NOLOGIN definer owners. The hosted `ops/retention.sql`
  scheduler remains owner-run because Supabase pg_cron already executes with
  that credential. Serving roles receive only the exact functions and columns
  they need.
- CI schema checks use `PROD_SCHEMA_READER_URL` (`schema_reader`), not the
  production admin DSN. The write credential belongs only to `db-migrate`.

### Agent and account safety

- ADK turns reserve monthly token quota in a durable PostgreSQL ledger before
  the first model call. Committed usage and active reservations are checked
  atomically; Redis is only a rebuildable cache. Missing/interrupted provider
  metadata retains the reservation instead of granting free spend.
- Mutating agent tools execute immediately on the authenticated user's
  explicit instruction — there is intentionally no separate human-approval
  gate (the user typing the instruction *is* the authorization). The
  boundary is the authenticated staff session plus per-role tool tiers and
  per-role/per-person daily call caps. The approval tables/endpoints are
  unused legacy schema. Money tools are idempotent where the underlying
  operation supports it.
- Agency API keys expire (90-day default, 365-day maximum), rotate, revoke
  with a reason, support exact tool scopes and optional source CIDRs checked
  against the trusted caller IP, and no longer honour `*`. MCP evaluates tool
  annotations per call; the email comms tool requires `comms:send`.
- Tenant staff can enroll TOTP MFA with hashed single-use recovery codes.
  Secrets are 48-byte AES-GCM ciphertext bound to tenant/user with AAD and
  encrypted with `MFA_ENCRYPTION_KEY`. MFA definers execute only as the
  dedicated `auth_runtime` role. Enabling/disabling MFA revokes the user's
  existing staff sessions. `REQUIRE_OWNER_MFA` is the post-enrollment
  enforcement switch; bootstrap uses a short-lived single-use capability.
- Docker bases, workflow service images and the Vercel CLI are digest/checksum
  pinned. CI generates an SBOM, scans the image with Trivy and attests build
  provenance.

### Operator actions required for this release

1. Rotate any credential that has ever lived in a tracked `.env*` file
   (staging DB passwords, Upstash URL, LLM key, admin/client tokens).
2. Set `DELIVERY_AUTH_TOKEN` (≥32 chars) on the active Edge function and in
   Vault as `delivery_auth_token`; configure `delivery_functions_url` and
   re-run `ops/schedule-reminders.sql` so pg_cron sends the Bearer header.
3. Provision independent passwords for `app_runtime`, `platform_admin`,
   `agency_runtime`, `auth_runtime`, `schema_reader`, `delivery_caller`, and
   `backup_reader`. `AUTH_DATABASE_URL` must authenticate as `auth_runtime`.
4. Apply the **expand** phase through migration 110:
   `db-migrate.yml` with `command=apply` and `phase=expand`. Re-run
   `ops/retention.sql`; verify login/MFA audit inserts and the quota ledger.
5. Deploy the backward-compatible DFD frontend, then the new backend. The
   deploy gate runs `migrate check --phase expand`; migration 111 is
   intentionally deferred until old backend instances are drained.
6. After the new backend is verified, run `db-migrate.yml` with
   `command=apply`, `phase=contract`. This removes direct `app_runtime`
   registry access. Run a final all-phase `migrate check`.
7. Never roll back to a pre-111/pre-MFA binary after the contract phase.
   Set GitHub variable `MIN_COMPATIBLE_SHA` to the first post-MFA/post-111
   commit; the deploy rollback step refuses older targets.
8. Configure exact serving roles, `REDIS_URL=rediss://...`,
   `TRUSTED_PROXY_MODE`, `PUBLIC_API_HOST`, and `FRONTEND_URL`. Remove
   `DATABASE_ADMIN_URL` from Vercel runtime.
9. Generate `MFA_ENCRYPTION_KEY`, deploy it, enroll every owner, then enable
   `REQUIRE_OWNER_MFA=true`. Existing malformed/legacy MFA ciphertext fails
   closed and requires re-enrollment.
10. Create/rotate agency API keys with explicit scopes. The email comms tool
    requires `comms:send`; MCP no longer infers tool capability from HTTP POST.
11. Configure encrypted offsite backups exactly as `ops/BACKUP.md` describes;
    run a manual backup + restore drill and record the object checksum.
12. Keep `REPORT_BUCKET` private, use a separate public `MEDIA_BUCKET`, and
    re-check `origin_suffix_rules` for unsafe shared-provider suffixes.
    Configure a Supabase Storage lifecycle rule for `reports/` as the final
    object-reclamation backstop; manifests and the build-time sweeper are the
    database-side controls.
