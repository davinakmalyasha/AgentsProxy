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
- `app_runtime` cannot DELETE/TRUNCATE the tenant registry or UPDATE/DELETE
  the usage ledger; `anon`/`authenticated`/`service_role` hold no
  public-schema grants.
- `usage` has non-negative CHECK constraints on input/output tokens and cost.
- `admin_audit_log` is append-only: UPDATE may only fill in status/duration,
  DELETE is restricted to the postgres owner (retention). `auth_audit_log`
  records login outcomes with `sha256(tenant \x00 email)`, never a raw address.
  Migration 100 repairs the 099 grant/revoke ordering, so the runtime role can
  append but still cannot read the ledger.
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
  otherwise. Production must set `TRUSTED_PROXY_CIDRs` (or run on Vercel).
- Reports and PDFs use a sanitized `Content-Disposition`; report files on
  local disk are 0600 in a 0700 tree.

### Sessions and throttles

- Agency JWTs: 24h tokens with an immutable 7-day absolute `session_started_at`
  ceiling; issuer/expiry verified. Sliding refresh preserves that start and
  no longer resets the cap. Staff sessions (`authapi`) are 7 days.
- Redis outages degrade rate limiting and login throttling to a per-process
  bucket instead of failing open. Money caps (quota, per-role calls) remain
  fail-closed.
- The `ADMIN_API_KEY` gate has a dedicated 10/min bucket, constant-time
  hashed comparison, and logs denied attempts.

### Operator actions required for this release

1. Rotate any credential that has ever lived in a tracked `.env*` file
   (staging DB passwords, Upstash URL, LLM key, admin/client tokens).
2. Set `DELIVERY_AUTH_TOKEN` (≥32 chars) on both Edge functions and in Vault
   as `delivery_auth_token`; re-run `ops/schedule-reminders.sql` so pg_cron
   sends the header.
3. Apply migrations 099 and 100 (`db-migrate` workflow), then re-run
   `ops/retention.sql` to pick up the audit-ledger and PII retention rows.
   Verify the app can insert a login audit row after 100.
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
