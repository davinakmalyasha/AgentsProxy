# Vercel deployment (Go service)

Separate Vercel **project** from every client frontend. Two reasons, both
load-bearing rather than cosmetic:

1. **Secrets.** This service holds `LLM_API_KEY`, `ADMIN_API_KEY`,
   `DATABASE_URL`, `REDIS_URL` — platform-wide
   secrets shared by every tenant. A frontend project must never be able
   to read them. Separate projects give the Go service its own env
   namespace.
2. **Deploy independence.** A Go change should not rebuild and redeploy
   every client site, and one client's build failure must not block the
   backend.

The Go runtime auto-detects `cmd/server/main.go` and sets `GOOS=linux`,
producing a native binary — **not** Wasm. Vercel downloads the toolchain
named in the `go` directive and caches it; the first build on a brand-new
Go version can fail while the mirror catches up.

Each client frontend is its own project. Vercel Hobby quotas are
**per account**, not per project, so splitting costs no extra quota.

## Env vars

Set in the dashboard, never in git.

> **Never run `vercel env rm NAME preview` for a variable that is shared
> with Production.** Vercel stores one entry per key with a target list;
> removing the Preview target through the CLI can remove the entire entry,
> including Production. Use the dashboard's per-environment editor, or
> duplicate the value into a separate Preview entry first. This exact
> mistake caused a production boot failure on 2026-11-20 (`ENV` and the
> database/Redis/LLM values disappeared from Production). The previous
> deployment kept serving because Vercel pins a deployment's environment at
> build time.

| Var | Vercel value | Why |
|---|---|---|
| `BACKGROUND_TICKERS` | `false` | Both the reminder ticker and the notify drain loop assume a long-lived process. Vercel destroys it between requests, so they would never fire and Supabase owns delivery instead. **Getting this wrong means reminders silently never fire.** |
| `ENV` | `production` | Strict enum; production tightens CORS and rejects a wildcard origin. |
| `RUN_MIGRATIONS` | `false` | **Must be false on Vercel.** Preview and production refuse to boot with it true. Production DDL runs through the manual `db-migrate` workflow. |
| `DATABASE_URL` | Supavisor **6543** TX pooler | Transaction mode. Add `?pgbouncer=true`. Must connect as `app_runtime`; a superuser or BYPASSRLS role fails the boot check. |
| `PLATFORM_DATABASE_URL` | Supavisor **6543**, `platform_admin` | NOBYPASSRLS admin/worker plane; required outside development. |
| `AGENCY_DATABASE_URL` | Supavisor **6543**, `agency_runtime` | NOBYPASSRLS agency plane; required outside development. |
| `AUTH_DATABASE_URL` | Supavisor **6543**, `auth_runtime` | NOBYPASSRLS staff-session/MFA plane; required outside development. |
| `PUBLIC_API_HOST` | `agents-proxy-nine.vercel.app` | Canonical bare host for direct-origin HTTPS redirects. |
| `DATABASE_ADMIN_URL` | unset on Vercel | Deploy-step credential only. The server opens it only when `RUN_MIGRATIONS=true`, which Vercel forbids. |
| `DB_USE_SIMPLE_PROTOCOL` | `true` | 6543 is pgbouncer; no extended-query prepared statements. Required. |
| `DB_POOL_MIN` | `0` | No warm connections — there is no long-lived process |
| `DB_POOL_MAX` | `2` | **Per instance.** The default of 20 would let 20 concurrent lambdas open 400 connections into Supabase |
| `TRUSTED_PROXY_CIDRS` | unset | Vercel overwrites `X-Forwarded-For` at its edge. Set only for a self-managed proxy in front of a non-Vercel deploy. |
| `TRUSTED_PROXY_MODE` | `overwrite` | Explicit topology. Use `append` only for a proxy that appends the peer to XFF. |
| `ALLOW_ORIGINS` | explicit HTTPS origin CSV | Production rejects `*`; DB-backed origin rules are added to this static list. |
| `ALLOW_REMOTE_DB` | unset | Staging only. Production is remote by definition; Preview carries no database at all. |
| `EXPECTED_DB_REF` | production Supabase ref | Pins runtime, platform, agency and admin DSNs to this project. A copied staging DSN fails boot. |
| `REDIS_URL` | `rediss://…` **in ap-southeast-1 (Singapore)** | Cache, quota, rate limits — every request pays 1–3 sequential Redis round trips, so a cross-region Upstash adds 100–500ms per request. Same-region (`sin1` ↔ ap-southeast-1) keeps them at ~1–2ms. |
| `LLM_BASE_URL` / `LLM_API_KEY` / `LLM_MODEL` | as `.env` | |
| `ADMIN_API_KEY` | 64 hex chars | |
| `MFA_ENCRYPTION_KEY` / `REQUIRE_OWNER_MFA` | base64 32-byte key / false initially | Deploy the key, let owners enroll, then enforce. Losing the key requires re-enrollment. |
| `REPORT_WORKER_TOKEN` | 64 hex chars | Enables the deferred report worker endpoint (`POST /v1/internal/report-jobs/build`, migration 064). Must match the Supabase Vault secret `report_worker_token` used by the `report-jobs-tick` cron. Empty disables the endpoint (503). |
| `SCHEDULED_WORKER_TOKEN` | 64 hex chars, distinct from `REPORT_WORKER_TOKEN` | Enables token-guarded scheduled jobs (`POST /v1/internal/scheduled/{slug}/{name}`; currently dblessing reminders via `ops/schedule-dblessing-reminders.sql`). Must match Vault secret `scheduled_worker_token`. Empty disables the surface (503). |
| `VAPID_PUBLIC_KEY` / `VAPID_PRIVATE_KEY` / `VAPID_SUBJECT` | generated pair (`npx web-push generate-vapid-keys`) | Web Push sender (both keys required or push stays disabled and due rows are preserved). DBlessingKost additionally needs the matching `NEXT_PUBLIC_VAPID_PUBLIC_KEY` at build time. See RUNBOOK §14. |
| `SENTRY_DSN` | optional | Empty disables Sentry entirely |

## Deploy

Production promotion is controlled by `.github/workflows/deploy.yml`, not
Vercel Git auto-deploy (`vercel.json` sets `git.deploymentEnabled.main =
false`). A merge to `main` runs CI; a successful CI run triggers the deploy
workflow, which:

1. runs `cmd/migrate check --phase expand` against production (read-only hard gate);
2. builds a production artifact and deploys it with `--prod --skip-domain`
   so the alias does not move yet;
3. runs `cmd/smoke` against the staged URL (version, Centrum public reads,
   unauthenticated records 401, CORS preflight, retired alias 404);
4. promotes the staged deployment with the Vercel REST API
   (`POST /v10/projects/{projectId}/promote/{deploymentId}`) and runs the
   same smoke on the production alias; a post-promotion failure promotes the
   captured previous deployment back. The API is used instead of
   `vercel promote` because CLI 66.6.0's scoped-token preflight fails with
   `User not found` even when the project token can build and stage.

```bash
gh workflow run deploy.yml --ref main
```

The deploy workflow never applies DDL. Production DDL remains a separate,
auditable step:

```bash
gh workflow run db-migrate.yml -f command=apply -f phase=expand
# After the new backend is live and old instances are drained:
gh workflow run db-migrate.yml -f command=apply -f phase=contract
```

Run it from `main` (the workflow always checks out `main`). The workflow is
gated by the GitHub `production` Environment, which is restricted to protected
branches. GitHub Free does not support required reviewers; on a plan that does,
add them. It applies platform migrations and every `projects/<slug>/`
migration, verifies the ledger is clean, then prints both ledgers. Never run
`cmd/migrate` from a laptop against production; the local `.env` has no remote
credentials and `ENV=development` refuses them.

Required deploy configuration: `VERCEL_TOKEN` (project-scoped is enough
because promotion uses the REST API), `PROD_SCHEMA_READER_URL`,
`PROD_DATABASE_ADMIN_URL`, and `VERCEL_AUTOMATION_BYPASS_SECRET` as
`production` environment secrets; `VERCEL_ORG_ID`, `VERCEL_PROJECT_ID`,
`PROD_DB_REF`, and `MIN_COMPATIBLE_SHA` as variables. The
bypass secret is required while deployment protection covers staged URLs.

A dashboard redeploy bypasses the gate. Use it only as break-glass, after
running `cmd/migrate check --phase expand` against production (or `--phase all` after the contract release).

Fluid Compute defaults to a 300s cap on every plan (Hobby maximum).
It comfortably covers one agent turn (`adkrunner.TurnTimeout` 80s +
10s flush slack inside the server's `WriteTimeout`).

## What you will feel

- **1–3s cold start per request.** Each inbound request boots a fresh
  process: Sentry init, config, four serving PG pools (tenant, platform,
  agency, auth), Redis.
  If `Fluid Active CPU` ever becomes the constraint, the lever
  is that boot work, not the request path.
- **No migration check on cold start.** `RUN_MIGRATIONS=false` means boot
  skips the ledger entirely. Production migrations run through the manual
  `db-migrate` workflow, which applies platform migrations and each
  `projects/<slug>/migrations/` inside its schema, and verifies every ledger
  checksum. A preview never reaches a database at all.

Neither is a correctness problem. Both are why `BACKGROUND_TICKERS=false` and
Supabase-side delivery are required rather than optional.

## Scheduled jobs & backups

| Where | Job | Schedule (UTC) | What |
|---|---|---|---|
| Supabase pg_cron | `reminder-tick` | `*/2` | probe-gated Edge invocation (only when a reminder is due) |
| Supabase pg_cron | `reaper-tick` | `*/5` | hands back orphaned claims (older than 10 min) |
| Supabase pg_cron | `retention-tick` | `17 20` (03:17 WIB) | batched deletes: sessions 7d, sent reminders 90d, dead 30d, usage 400d, archived notify 14d, events 180d, report backstop |
| Supabase pg_cron | `dblessing-reminders-tick` | `0 0 * * *` (07:00 WIB) | D'Blessing daily reminder generation via token-guarded scheduled endpoint. No-op until Vault `scheduled_worker_url` + `scheduled_worker_token` exist and backend `SCHEDULED_WORKER_TOKEN` matches (see `ops/schedule-dblessing-reminders.sql`). Alert if no system-actor `reminder.run` audit row for >25h. |
| Supabase pg_cron | `report-jobs-tick` | `* * * * *` | deferred report builds (064): probe-first (two indexed probes, no writes when idle), reaps stale `working` jobs, then posts ONE build to the backend worker. No-op until the Vault secrets `report_worker_url` + `report_worker_token` exist (see `ops/schedule-report-jobs.sql`). |
| GitHub Actions | `backup.yml` | `0 */2` + `30 */2` | pg_dump → age encryption → S3 offsite + encrypted 7-day artifact → restore-smoke into postgres:17 |
| GitHub Actions | `smoke.yml` | `*/30` | backend `/healthz`, Centrum API, DFD catalog (3 attempts each) |
| GitHub Actions | `schema-check.yml` | `17 2` (09:17 WIB) | read-only `migrate check` against production |
| GitHub Actions | `security.yml` | Mondays 06:17 | govulncheck + gitleaks |

- pg_cron evaluates schedules in the **database** timezone (UTC on
  Supabase). The first retention install said "03:17 local" and actually
  fired at 03:17 UTC; corrected 2026-10-19.
- GitHub scheduled runs can queue late (tens of minutes); that is normal
  and does not affect correctness.
- Backup credential: migration 062 creates `backup_reader`
  (`LOGIN BYPASSRLS` + `pg_read_all_data`). `ops/backup.sh` refuses to dump
  if the connected role lacks `BYPASSRLS`. BYPASSRLS is load-bearing:
  every tenant table is FORCE RLS, and a NOBYPASSRLS reader would dump
  **empty tables**. The password lives only in the GitHub secret
  `BACKUP_DATABASE_URL` (pooler session mode, `sslmode=require`). Rotate
  like any privileged credential.
- Dump scope is `public`+`private` plus every `project_*` schema. Platform schemas
  (auth/storage/vault) are Supabase-managed and covered by the platform's
  daily WAL-G backups; including them breaks portable restores and drags
  platform PII (auth password hashes) into the artifact. Platform PITR is
  off (`pitr_enabled=false`); the two-hourly dump is the independent,
  off-platform copy. RPO is up to 2 hours when the scheduler runs; GitHub
  schedules are best-effort. Supabase PITR (7-day retention) is available as
  a $100/month add-on but is not enabled.
- Verify: `gh run list --workflow backup.yml --limit 3`, then follow
  `ops/BACKUP.md`. The workflow downloads the encrypted S3 object, verifies its
  checksum, decrypts it with the environment-held age identity, restores into
  a scratch database and deletes the plaintext. Never download a plaintext
  GitHub artifact; only `db-backup-encrypted` is retained. The smoke job also
  connects as `app_runtime` and asserts non-zero `private.tenant_lookup` and
  `project_centrum.sports_facilities` rows.
- Scheduled workflows are best-effort. `smoke.yml` now fails when the latest
  successful backup is more than four hours old, so missed dumps are visible.
  Enable Supabase PITR or an external scheduler if a guaranteed sub-2-hour
  RPO is required.
