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

- Webhooks, MCP endpoints, and the Supabase Edge push drivers are validated
  and dialed through `internal/netguard`: HTTPS only (loopback HTTP in
  development), no credentials in the URL, no redirects, and private/
  loopback/link-local/metadata addresses rejected at connect time.
- Edge functions require `DELIVERY_AUTH_TOKEN` as a Bearer secret; the
  `delivery_auth_token` Vault secret must be set before deploying.
- Redis must be `rediss://` with a password outside development; boot fails
  otherwise. Production must set `TRUSTED_PROXY_MODE=overwrite` or `append`
  explicitly (Vercel defaults to overwrite) and list non-loopback proxy CIDRs.
- Reports and PDFs use a sanitized `Content-Disposition`; report files on
  local disk are 0600 in a 0700 tree. Download tickets are one-time, expire
  after 10 minutes, carry a token-hash JTI, and send `no-referrer`/`noindex`.

### Sessions and throttles

- Agency JWTs: 24h tokens with an immutable 7-day absolute `session_started_at`
  ceiling; issuer/expiry verified. Sliding refresh preserves that start and
  no longer resets the cap. Staff sessions (`authapi`) are 7 days.
- Redis outages degrade rate limiting and login throttling to a per-process
  bucket instead of failing open. Money caps (quota, per-role calls) remain
  fail-closed.
- The `ADMIN_API_KEY` gate has a dedicated 10/min bucket, constant-time
  hashed comparison, and logs denied attempts.

### Runtime role split (migrations 101–105)

- `cmd/server` never serves requests on `DATABASE_ADMIN_URL`. It opens that
  credential only for an optional boot migration, then closes it.
- `PLATFORM_DATABASE_URL` uses `platform_admin` (NOBYPASSRLS) for `/v1/admin`,
  tenant health, report-worker RPCs and fixed-cutoff maintenance.
- `AGENCY_DATABASE_URL` uses `agency_runtime` (NOBYPASSRLS) for `/api/v1`,
  `/api/agent` and `/mcp`; 082 keeps those tables away from `app_runtime`.
- Cross-tenant report, reminder, notification, approval, MFA and retention
  work runs through NOLOGIN definer owners. Runtime credentials receive
  EXECUTE only, not table grants.
- CI schema checks use `PROD_SCHEMA_READER_URL` (`schema_reader`), not the
  production admin DSN. The write credential belongs only to `db-migrate`.

### Agent and account safety

- ADK turns reserve monthly token quota before the first model call, meter
  every provider response, and commit actual usage atomically. A failed
  reservation fails closed; a local setup failure refunds it.
- Every `Mutating` tool requires a human approval capability. The runtime
  creates a five-minute, argument-hash-bound approval; an authenticated
  owner approves/denies it; execution atomically consumes it. Money tools
  use the approval UUID as an idempotency key.
- Agency API keys expire (90-day default, 365-day maximum), rotate, revoke
  with a reason, support exact read/write scopes and optional source CIDRs,
  and no longer honour `*`.
- Tenant staff can enroll TOTP MFA with hashed single-use recovery codes.
  Secrets are AES-GCM ciphertext encrypted with `MFA_ENCRYPTION_KEY`.
  `REQUIRE_OWNER_MFA` is the post-enrollment enforcement switch.
- Docker bases, workflow service images and the Vercel CLI are digest/checksum
  pinned. CI generates an SBOM, scans the image with Trivy and attests build
  provenance.

### Operator actions required for this release

1. Rotate any credential that has ever lived in a tracked `.env*` file
   (staging DB passwords, Upstash URL, LLM key, admin/client tokens).
2. Set `DELIVERY_AUTH_TOKEN` (≥32 chars) on both Edge functions and in Vault
   as `delivery_auth_token`; re-run `ops/schedule-reminders.sql` so pg_cron
   sends the header.
3. Apply migrations 099–105 (`db-migrate` workflow), then re-run
   `ops/retention.sql` to pick up the audit-ledger, approval and PII retention
   rows. Verify the app can insert a login audit row after 100.
4. Delete stale local artifacts: `dump.rdb`, `*.exe`, `.tmp/`, `.vercel/`.
5. Confirm `DATABASE_URL` uses `app_runtime` (boot now rejects a superuser
   runtime DSN outside development) and `REDIS_URL` uses `rediss://`.
6. Deploy migration 100 before the new binary. It adds
   `password_login_enabled`, signup/OTP capabilities, report-job expiry and
   repairs the auth-audit grant. Rotating all Google-only password hashes is
   intentional: those users sign in with Google.
7. Update the frontend contract: `POST /auth/register` now returns
   `signupSecret`; `/auth/register/verify` and `/auth/register/resend` require
   it; `/auth/login/verify` requires `otpToken` instead of `userId`.
8. The agency dashboard is SUPERADMIN-only; EDITOR is content-only and no
   longer has client-portal/order access. Configure `FRONTEND_URL` to the
   exact frontend origin so `SameOrigin` accepts cookie mutations.
9. Create a separate public `MEDIA_BUCKET` for uploads. Never make
   `REPORT_BUCKET` public. Re-check `origin_suffix_rules`: public-suffix and
   shared-provider suffix rules are now rejected.
10. Apply migrations 101–105 before deploying this binary. Set random
    passwords for `platform_admin`, `agency_runtime` and `schema_reader`
    out-of-band; put their DSNs in `PLATFORM_DATABASE_URL`,
    `AGENCY_DATABASE_URL` and `PROD_SCHEMA_READER_URL`. Remove
    `DATABASE_ADMIN_URL` from the Vercel runtime environment.
11. Move `PROD_DATABASE_ADMIN_URL` to the `production` GitHub Environment
    (Team plan) or a separate deploy-only repository/secret manager. On
    GitHub Free, environment labels are not a secret boundary. Restrict
    Actions to selected workflows/actions and require `main` for production.
12. Configure encrypted offsite backups exactly as `ops/BACKUP.md` describes;
    run a manual backup + restore drill and record the object checksum.
13. Generate `MFA_ENCRYPTION_KEY` (`openssl rand -base64 32`), store it in the
    secret manager, deploy it, let owners enroll at `/v1/auth/mfa/enroll`,
    then enable `REQUIRE_OWNER_MFA=true`. Losing the key requires re-enrollment.
14. Create/rotate agency API keys from the SUPERADMIN API-key screen. Existing
    keys receive 90-day expiry and wildcard scopes are narrowed to `agent`.
15. Configure `TRUSTED_PROXY_MODE` explicitly. Self-hosted proxies must either
    overwrite XFF (`overwrite`) or append the peer (`append`); verify with a
    spoofed-header request before production.
