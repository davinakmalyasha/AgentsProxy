# RUNBOOK — D:\MyProject\AgentsProxy

> Operations guide for the deployed agents-proxy. Pair with `README.md` (what it is) and `ARCHITECTURE.md` (how it's built). This file lives in the repo so any operator has context.

---

## 1. Health & Liveness

```bash
curl -s https://<host>/healthz
# {"status":"ok","version":"<sha>","db":true,"redis":true}
```

The public health response is liveness-only and cached for two seconds. Pool
metrics and tenant counts are intentionally not exposed. If `db` or `redis` is
`false`, see "Service Down" below.

**External alerting (operator-owned, verify once after any deploy):**
GitHub Actions is not a pager — smoke failures open issues that nobody may
see for days. Set up both:
1. **UptimeRobot** (free tier is enough): HTTP(S) monitor on
   `GET https://agents-proxy-nine.vercel.app/healthz`, interval 5 min,
   alert on non-200. Also ping `https://centrumbadminton.web.id/api/health`
   if the Centrum cutover is complete.
2. **GitHub environment secret** `ADMIN_API_KEY` in the `production`
   Environment (Settings → Environments → production → Secrets). Without
   it `slo-burn.yml` now *fails loudly* every hour by design — a red
   slo-burn means "set the secret", not a traffic breach. Check the run
   log to distinguish (missing-secret error vs `[slo-alert]` issue).

---

## 1a. Agency auth, email, sessions

* **Sessions:** agency tokens default to 24 hours (`JWT_TTL_HOURS=24`) and have
  an immutable 90-day ceiling from first issue. Staff session tokens (`authapi`)
  also live 7 days. Refresh never extends the absolute ceiling. Logout, revoke,
  and password change invalidate existing sessions.
* **Superadmin:** password + 6-digit email code, or Google ("Continue with
  Google") with the same staff email + the same email-code step.
  `ENV=production` with no Resend config fails closed (`OTP_UNAVAILABLE`) —
  password or Google alone never logs in.
* **First admin / new admins:** `POST /api/v1/users` requires an existing
  SUPERADMIN, so the very first admin is created directly in the database
  (Supabase SQL editor or `psql`), then everyone else is added from the
  admin Clients page (`POST /api/v1/users`, role `SUPERADMIN` or `EDITOR`):
  ```sql
  INSERT INTO users (username, email, password_hash, role)
  VALUES ('admin', 'you@example.com', crypt('Choose-A-Strong-Password-123', gen_salt('bf')), 'SUPERADMIN');
  ```
  Log in once with that password, change it immediately
  (`/en/client/profile` → change password kills all other sessions), and
  optionally link Google on next login via the admin login page.
* **Client signup:** email + password + 6-digit code. Check
  `SIGNUP_ENABLED` and `GET /api/v1/auth/config`. The Resend sandbox sender
  (`onboarding@resend.dev`) can only mail the Resend account owner; verify
  `dfdagency.com` under Resend → Domains and set
  `EMAIL_FROM=DFD Agency <hello@dfdagency.com>` before enabling client signup.
* **Google:** CLIENT self-service plus staff sign-in for already-existing
  staff rows (verified email match links the Google subject; SUPERADMIN
  still completes the email-code step, EDITOR gets a session directly).
  Google never creates staff rows. The button needs `GOOGLE_CLIENT_ID`
  (API) and `NEXT_PUBLIC_GOOGLE_CLIENT_ID` (web).
* **Orders:** `POST /api/v1/orders` requires a session; the order is bound to
  `orders.user_id` and appears in the portal immediately. Guests use WhatsApp.
* **Local code without Resend:** run with `ENV=development RESEND_API_KEY=`
  and read `dev verification code` from the server log.

---

## 2. Logs (slog JSON → stdout)

All logs are JSON on stdout. Production runs on Vercel:
`vercel logs https://agents-proxy-nine.vercel.app`.

Quick filters:

```bash
# All errors
vercel logs https://agents-proxy-nine.vercel.app | grep '"level":"ERROR"'

# All panics
vercel logs https://agents-proxy-nine.vercel.app | grep '"msg":"panic recovered"'

# Per-client traffic (uses client_id in attrs)
vercel logs https://agents-proxy-nine.vercel.app | jq 'select(.client_id=="<uuid>")'

# Per-request via request_id (returned in X-Request-ID)
vercel logs https://agents-proxy-nine.vercel.app | jq 'select(.request_id=="<id>")'
```

---

## 3. Common Incidents

### 3.1 `429` Spike

- **What it means:** clients hitting `quota` (monthly) or `ratelimit` (per-minute).
- **Diagnose:**
  ```bash
  # Top clients by 429s in last 1h
  vercel logs https://agents-proxy-nine.vercel.app | grep '"status":429' | jq -r .client_id | sort | uniq -c | sort -rn | head
  ```
- **Fix:**
  - Quota exhaustion: `POST /v1/admin/clients` then `PATCH /v1/admin/clients/{id} {"monthly_quota_tokens": <new>}` to raise the cap. Or wait until the 1st of next month.
  - Rate limit: a noisy neighbour or a buggy client loop. Check `redis-cli` for `rl:*` keys:
    ```bash
    redis-cli -h <host> KEYS "rl:*" | head
    redis-cli -h <host> GET "rl:<clientID>:<YYYYMMDDHHmm>"
    ```
    PATCH the client to `status="paused"` while you sort it out.

### 3.2 LLM Provider Errors (502 from /v1/chat)

- **What it means:** the upstream (DeepSeek / mimo / etc.) returned non-2xx or timed out.
- **Diagnose:**
  ```bash
  vercel logs https://agents-proxy-nine.vercel.app | grep '"msg":"listen"'  # confirm LLM_BASE_URL
  vercel logs https://agents-proxy-nine.vercel.app | grep '"status":502'    # count of 502s
  ```
- **Fix:**
  - Provider outage: wait + `POST /v1/admin/clients` is unaffected. Chat returns 502 to the client widget; user sees a graceful error.
  - Bad `LLM_MODEL`: update `LLM_MODEL` env, then redeploy (Vercel → Deployments → Redeploy).
  - Bad `LLM_BASE_URL`: same — fix env, then redeploy.

### 3.3 Postgres Down

- `GET /healthz` returns 500 with `db:false`.
- Diagnose from a shell with an ad-hoc admin DSN (from the password manager,
  never stored in `.env`):
  ```bash
  psql "$DATABASE_ADMIN_URL" -c 'SELECT 1'
  ```
- Fix: see Supabase status page (prod) or `laragon start` (dev).

### 3.4 Redis Down

- `GET /healthz` returns 500 with `redis:false`.
- Cache misses fall back to the database. General rate limits use bounded
  process-local fallback buckets; agency hour-window intake/login throttles and
  quota admission fail closed. Durable quota reservations remain authoritative
  in PostgreSQL even when Redis is unavailable.
- Fix: restart Redis. Verify with `redis-cli -h <host> ping`, then confirm
  quota/rate-limit recovery in logs.

### 3.5 Sentry Not Receiving Events

- Check `SENTRY_DSN` is set in the Vercel project environment.
- Check `slog` output for `"msg":"sentry initialised"` on boot.
- Check sample rate: `TRACES_SAMPLE_RATE=0.1` means 10% of transactions — bump to `1.0` temporarily to confirm pipeline.

---

## 4. Roll-back

```bash
# 1. Identify the last good commit
git log --oneline -20

# 2. Revert (creates a new commit; safe)
git revert <bad-sha>
git push origin main

# 3. Wait for CI to pass; the deploy workflow stages the build, smokes it,
#    then promotes it. Vercel auto-deploy for main is disabled.
#    For an immediate binary rollback, promote the last known-good
#    production deployment via the Vercel REST API (the CLI 66.6.0
#    scoped-token promote/rollback path is broken — see ops/RUNBOOK-vercel.md):
vercel ls agents-proxy   # list deployments; promote via REST (see ops/RUNBOOK-vercel.md)
```

Database migrations follow expand/contract. Rolling the binary back does not
roll the schema back; the previous binary must tolerate the newer schema. A
destructive change is a later contract migration after the stability window,
not a revert.

**Compatibility floor:** migrations 079/080, 081, and Centrum 0005 and
0009–0011 removed `clients.project_key`, `project_centrum.sports_sessions`,
the legacy auth functions, `public.agent_staff_payments`,
`private.range_summary`, and `money_reader`. Migration 111 additionally
removes direct `app_runtime` registry access, and migrations 104–109 add API
key/MFA enforcement. Do not promote a binary older than this contract release:
it will fail on writes or auth and can restore password-only behavior. Roll
back only to a binary at or above this compatibility floor, or re-add a
compatibility object with a deliberate migration.

For data incidents, restore from the encrypted offsite backup described in
`ops/BACKUP.md`. Download the `.age` object and its checksum, verify the
checksum, decrypt with the offline identity, then pre-create the cluster roles:
```bash
psql "$DATABASE_ADMIN_URL" -v ON_ERROR_STOP=1 -f scripts/restore-roles.sql
gunzip -c backups/db-backup.sql.gz \
  | psql "$DATABASE_ADMIN_URL" -v ON_ERROR_STOP=1
psql "$DATABASE_ADMIN_URL" -v ON_ERROR_STOP=1 -f scripts/restore-grants.sql
```
`restore-grants.sql` re-applies definer-role schema grants; without it the
restored database boots but runtime roles cannot reach the definers.
The dump already contains both migration ledgers; do not re-run `migrate
apply` against a restored database. Verify as the runtime role:
```bash
psql "$DATABASE_ADMIN_URL" -c "SET ROLE app_runtime; SELECT count(*) FROM private.tenant_lookup('centrum')"
```
Supply `DATABASE_ADMIN_URL` ad hoc from the password manager. It must not
live in a local `.env`; the app refuses a remote database in development.

---

## 5. Environment variables

| Env | Default | Notes |
|---|---|---|
| `PORT` | 8080 | |
| `ENV` | development | strict enum: `development` / `staging` / `production`; anything else fails boot |
| `DATABASE_URL` | required | tenant runtime pool — **must be `app_runtime` (NOBYPASSRLS) in production**; boot rejects superuser/BYPASSRLS |
| `PLATFORM_DATABASE_URL` | dev fallback | **`platform_admin` (NOBYPASSRLS)**; `/v1/admin`, tenant health, report-worker and maintenance RPCs |
| `AGENCY_DATABASE_URL` | dev fallback | **`agency_runtime` (NOBYPASSRLS)**; `/api/v1`, `/api/agent`, `/mcp` and agency worker |
| `AUTH_DATABASE_URL` | dev fallback | **`auth_runtime` (NOBYPASSRLS)**; staff sessions and MFA only |
| `PUBLIC_API_HOST` | production default | canonical bare API hostname used for direct-origin HTTPS redirects |
| `DATABASE_ADMIN_URL` | empty | migrations/provisioning only; `cmd/server` opens it only when `RUN_MIGRATIONS=true`, then closes it |
| `EXPECTED_DB_REF` | empty | required for remote staging/production DSNs; every DSN must belong to that Supabase project |
| `ALLOW_REMOTE_DB` | false | staging-only opt-in for a remote database; development always rejects remote |
| `ALLOW_INSECURE_DB` | false | local docker-compose only; Vercel rejects it. Remote staging/production otherwise requires `sslmode=require` or stronger |
| `RUN_MIGRATIONS` | true in development, false otherwise | Vercel preview/production may never set true |
| `REDIS_URL` | localhost:6379 | production: `rediss://...` for TLS |
| `LLM_BASE_URL` | https://api.deepseek.com | |
| `LLM_API_KEY` | required | |
| `LLM_MODEL` | deepseek-chat | |
| `ADMIN_API_KEY` | required | 32+ bytes; the only thing that can call `/v1/admin/*` |
| `MFA_ENCRYPTION_KEY` | empty | base64 32-byte AES key for staff TOTP secrets; required for enrollment and `REQUIRE_OWNER_MFA` |
| `REQUIRE_OWNER_MFA` | false | enforce owner MFA after every owner has enrolled |
| `MAX_TOKENS_PER_REQUEST` | 2048 | |
| `RATE_LIMIT_PER_MINUTE` | 60 | per `client_id` post-auth; per `ip` pre-auth (`/v1/chat`) |
| `LOGIN_RATE_LIMIT_PER_MINUTE` | 10 | per tenant/email staff-login attempts per minute (Redis) |
| `LOGIN_LOCKOUT_FAILURES` / `LOGIN_LOCKOUT_MINUTES` | 5 / 15 | failed password checks before lockout, and the lockout window |
| `ALLOW_ORIGINS` | * | CSV; production: explicit origin list |
| `SENTRY_DSN` | empty | empty = no-op (Sentry disabled) |
| `SENTRY_ENV` | development | |
| `SENTRY_RELEASE` | empty | default: `-ldflags="-X main.Version=..."` |
| `TRACES_SAMPLE_RATE` | 0.1 | 0.0..1.0 |
| `DB_POOL_MIN` | 2 | runtime pool minimum connections; **0 on Vercel** |
| `DB_POOL_MAX` | 20 | runtime pool maximum connections; **2 on Vercel** |
| `DB_USE_SIMPLE_PROTOCOL` | false | **must be `true` on Vercel/Supavisor 6543** |
| `TRUSTED_PROXY_CIDRS` | empty | comma-separated trusted proxy ranges; `/0` rejected |
| `TRUSTED_PROXY_MODE` | overwrite in dev/Vercel | **required outside development**: `overwrite` or `append` |
| `JWT_SECRET` | empty | agency plane; 32+ chars when set; empty disables `/api/v1` with 503 |
| `VAPID_PUBLIC_KEY` / `VAPID_PRIVATE_KEY` / `VAPID_SUBJECT` | empty | PWA push; empty preserves pending reminders |
| `SUPABASE_URL` / `SUPABASE_STORAGE_KEY` | empty | durable report storage; empty writes local ephemeral files |
| `REPORT_BUCKET` / `REPORT_MAX_BYTES` | reports / 15000000 | report storage bucket and upload cap |
| `TEST_DATABASE_URL` | empty | tests only; local throwaway DB as `app_runtime` |
| `TEST_DATABASE_ADMIN_URL` | empty | tests only; local throwaway DB as `postgres` |
| `TEST_REDIS_URL` | empty | tests only; local Redis, DB 15 reserved (`redis://localhost:6379/15`) |

### 5a. Runtime role provisioning

Migrations 101 and 107 create `platform_admin`, `agency_runtime`,
`schema_reader`, and `auth_runtime` without passwords. Set independent random
passwords out-of-band (for example in the Supabase SQL editor, never in a
migration or repository file):

```sql
ALTER ROLE platform_admin PASSWORD '<random-64-hex>';
ALTER ROLE agency_runtime PASSWORD '<random-64-hex>';
ALTER ROLE auth_runtime PASSWORD '<random-64-hex>';
ALTER ROLE schema_reader PASSWORD '<random-64-hex>';
```

Then configure:

```text
PLATFORM_DATABASE_URL=postgres://platform_admin.<ref>:<password>@<pooler>:6543/postgres?sslmode=require&pgbouncer=true
AGENCY_DATABASE_URL=postgres://agency_runtime.<ref>:<password>@<pooler>:6543/postgres?sslmode=require&pgbouncer=true
AUTH_DATABASE_URL=postgres://auth_runtime.<ref>:<password>@<pooler>:6543/postgres?sslmode=require&pgbouncer=true
PROD_SCHEMA_READER_URL=postgres://schema_reader.<ref>:<password>@<pooler>:5432/postgres?sslmode=require
```

`PROD_SCHEMA_READER_URL` belongs to the GitHub `production` Environment, not
Vercel. `DATABASE_ADMIN_URL` belongs only to `cmd/migrate`/`cmd/provision` (and
the optional boot-migration path on long-lived hosts). The server verifies
the exact four serving role names and rejects superuser, BYPASSRLS,
CREATEROLE, CREATEDB, or replication attributes before it starts.

The audited alternative to the SQL editor is `db-migrate.yml` with
`command=provision-roles`. It reads `PROVISION_PLATFORM_ADMIN_PASSWORD`,
`PROVISION_AGENCY_RUNTIME_PASSWORD`, `PROVISION_AUTH_RUNTIME_PASSWORD`, and
`PROVISION_SCHEMA_READER_PASSWORD` from the `production` environment, refuses
empty or short values, and runs the same `ALTER ROLE` statements. Remove those
secrets after the values are stored in the password manager and Vercel.

### 5b. Environment safety (enforced before any DB connection)

* `ENV=development` + any non-loopback database host → boot fails. A
  production DSN on a laptop cannot be used, even with
  `ALLOW_REMOTE_DB=true`.
* `ENV=staging` + remote host requires `ALLOW_REMOTE_DB=true`.
* `EXPECTED_DB_REF` (production and staging) makes the remote-host rule
  identity-based: the pooler username (`role.<ref>`) or direct host
  (`db.<ref>.supabase.co`) must contain the configured ref. This is what
  stops a copied staging DSN from booting production and vice versa.
* `VERCEL_ENV=production` requires `ENV=production`; `VERCEL_ENV=preview`
  rejects `ENV=production`.
* `RUN_MIGRATIONS=true` on Vercel preview/production → boot fails.
* `ENV=production` + any serving role with `rolsuper` or `rolbypassrls` →
  boot fails. The log lines identify `DATABASE_URL`, `PLATFORM_DATABASE_URL`
  and `AGENCY_DATABASE_URL` with their verified role names.
* Vercel Preview must have **no** production variables. A backend preview
  fails with `DATABASE_URL is required`; that is the intended fail-closed
  state until the staging project exists.

### 5c. Secret rotation

Generate URL-safe values (`openssl rand -hex 24`), store them in the password
manager first, then rotate in this order. Never paste a secret into chat or a
shell history.

| Role | Used by | Rotate | Update | Verify |
|---|---|---|---|---|
| `app_runtime` | Vercel Production `DATABASE_URL` | `ALTER ROLE` in Supabase SQL editor | Vercel Production env, then redeploy | `/healthz` + one tenant read |
| `platform_admin` | Vercel Production `PLATFORM_DATABASE_URL` | `ALTER ROLE` | Vercel Production env, then redeploy | `/v1/admin` read + report worker claim |
| `agency_runtime` | Vercel Production `AGENCY_DATABASE_URL` | `ALTER ROLE` | Vercel Production env, then redeploy | agency login + one portal read |
| `schema_reader` | GitHub `PROD_SCHEMA_READER_URL` | `ALTER ROLE` | GitHub production environment secret | `schema-check` workflow |
| `postgres` | GitHub production `PROD_DATABASE_ADMIN_URL` only | Supabase dashboard → **Reset database password** (not raw SQL; pg_net/internal services) | GitHub production environment secret; never Vercel runtime | `db-migrate` workflow `check` |
| `backup_reader` | GitHub `BACKUP_DATABASE_URL` | `ALTER ROLE` | GitHub secret | run the backup workflow |
| `delivery_caller` | Edge Function `DELIVERY_DATABASE_URL` | `ALTER ROLE` | Supabase Edge Function secret | next reminder tick / function log |
| MFA encryption key | Vercel Production `MFA_ENCRYPTION_KEY` | generate a new 32-byte key only during a planned re-enrollment window | secret manager + Vercel Production env | owner enrolls with the new key before `REQUIRE_OWNER_MFA` |
| Vercel project token | GitHub `production` / `VERCEL_TOKEN` | Vercel Account Tokens; project scope, 90-day expiry | GitHub production secret | run `deploy.yml` |
| Vercel bypass | GitHub `production` / `VERCEL_AUTOMATION_BYPASS_SECRET` | Vercel Deployment Protection → Protection Bypass for Automation | GitHub production secret | staged smoke in `deploy.yml` |

Existing pooled sessions survive a password change; new connections fail
until the consumer has the new value. Do `postgres` last, in a low-traffic
window.

Create a calendar reminder about 10 days before the Vercel token expires.
Rotation is: create a new project-scoped token, replace the GitHub environment
secret, run one gated deploy, then revoke the old token. The Deployment
Protection bypass secret has no expiry; rotate it the same way, and revoke the
old bypass after the staged smoke passes. Do not put either value in chat, a
shell history, or the repository.

Supavisor's **session** pooler (port 5432) can reject a just-changed password
for roughly 10–20 seconds while it refreshes its credential cache. The
transaction pooler (6543) often accepts it immediately. Wait and retry the
5432 check before concluding the rotation failed; do not rotate again on the
first auth error. Session mode is required for `pg_dump`, so the backup
credential must be verified on 5432, not 6543.

Both `backup_reader` and `delivery_caller` were rotated and verified in
November 2026. Their current values live only in the GitHub secret and the
Supabase Edge secret; if either is lost, rotate again rather than trying to
recover it from logs or a deployment.

## 6. Feature toggle (instant or ≤15 min)

`PATCH /v1/admin/clients/{id} {"features":["records","menu","booking"]}` — the cache entry is evicted on the way out, so the next request sees the new feature set. The client cache TTL is now 60 seconds (was 15 minutes), so a Redis outage bounds stale entitlements to one minute. For an immediate cross-instance fence use `PATCH {"status":"paused"}`, which also fences at the database (every tenant transaction re-checks `clients.status`).

## 7. Escape-hatch decision rule

A request is **in-request** when:
- it finishes in <300ms, AND
- it touches no third-party API that needs a secret, AND
- it does not need to write to a non-proxied storage (e.g. an external billing API).

Otherwise: **Edge Function** (DFD Supabase Edge Functions or a Hostinger serverless endpoint). The proxy stays the canonical path for LLM, cache, and tenant CRUD; the Edge Function handles the side trip.

---

## 8. Client Onboarding (DFD agent flow)

**Order matters.** A project tenant is born folder-first: the
`projects/<slug>/` folder and its schema must exist **before** the client
row does — the admin API never creates DDL, and it returns 409 until the
schema and ledger are complete. The curl shortcut below exists only for
**platform tenants** (shared `public` schema, no folder); for a real
project tenant follow the ordered steps first.

### 8a. Platform tenant (DB row only — quick, limited)

No code, no folder, no rebuild. Shared `public` schema + generic feature
set only; **no staff login** (no project auth provider) and a minimal
agent. Good for a records-only integration, not a full client site.

```bash
ADMIN="Authorization: Bearer $ADMIN_API_KEY"

# 1. Create client (one-time per client)
curl -s -X POST https://<host>/v1/admin/clients \
  -H "$ADMIN" -H "Content-Type: application/json" \
  -d '{"name":"warung-sari","tenant_id":"warung-sari","vertical":"fnb","monthly_quota_tokens":500000}'
# -> returns {id, name, tenant_id, token, schema, monthly_quota_tokens}
#    The token is shown ONCE. Save it now.
#    This example creates a PLATFORM tenant: omit "schema" and it
#    lands in public. For a project tenant add
#    "schema":"project_<slug>" — that requires
#    projects/<slug>/project.json on the server build plus a clean
#    project ledger (run migrate first), or the admin API refuses it
#    with 400/409. Every project, including centrum, uses
#    project_<slug>.

# 2. Inject into the new frontend project:
#    NEXT_PUBLIC_AGENTS_PROXY_URL=https://<host>
#    NEXT_PUBLIC_AGENTS_PROXY_TOKEN=<token from step 1>
#    NEXT_PUBLIC_AGENTS_PROXY_TENANT=warung-sari
#    NOTE: the client token grants full business-data writes for the
#    tenant (see ARCHITECTURE §security model). NEXT_PUBLIC_ means it is
#    public by design — scope sensitive deployments accordingly and
#    rotate on any suspected leak.

# 3. Verify (new projects use the project-scoped prefix)
curl -s https://<host>/v1/p/warung-sari/records -H "X-Client-Token: <token>"
# -> 200, items: []  (empty until first POST)

# 4. Suspend / resume
curl -X PATCH https://<host>/v1/admin/clients/<id> \
  -H "$ADMIN" -H "Content-Type: application/json" \
  -d '{"status":"paused"}'
```

### 8b. Project tenant (real custom client — ordered)

1. **Code + folder:** create `projects/<slug>/project.json`,
   `migrations/*.sql` (must include `tenant_records` with RLS),
   `backend/<feature>/` packages, optional `backend/auth/` provider, and
   `agent/tools/*.go`. Run `go generate ./...` (regenerates
   `internal/projectsgen`), rebuild, and deploy — manifests are
   compile-time embedded, so even a persona wording change needs a deploy.
2. **Migrate before the client row exists:** production uses the gated
   `db-migrate` workflow; local/staging may use
   `go run ./cmd/migrate apply` (`--migrate` on provision is refused under
   `ENV=production`).
3. **Provision the row + first owner** (prints token/password once,
   pauses the tenant if owner seeding fails):

```bash
export AGENTS_PROXY_URL=https://<host>
export ADMIN_API_KEY=...                    # from the password manager

go run ./cmd/provision --slug <slug> --name "<Name>" \
  --owner-email owner@<client>.example --generate-owner-password
```

4. **Register the frontend origin for CORS** — origins are rows, created
   with the client or via `POST /v1/admin/origins`. Without the row the
   browser cannot call the API from the new domain.
5. **Frontend:** separate Vercel project (template repo per
   `projects/README.md`), env `NEXT_PUBLIC_AGENTS_PROXY_URL/TOKEN/TENANT`,
   custom domain + DNS, then verify
   `GET /v1/p/<slug>/records` → 200 empty.
6. **Handover security checklist:** owner MFA enrollment
   (`REQUIRE_OWNER_MFA` after enrollment), token rotation path, report
   bucket env (`SUPABASE_URL`/`SUPABASE_STORAGE_KEY` for Excel exports),
   VAPID keys if push reminders are wanted, and a tested suspend path
   (`PATCH status=paused`).

Worked example (step 3, local/staging DDL via the guarded CLI):

```bash
export AGENTS_PROXY_URL=https://<host>
export ADMIN_API_KEY=...                    # from the password manager

go run ./cmd/provision --slug warung-sari --name "Warung Sari" \
  --owner-email owner@warung-sari.example --generate-owner-password
```

`cmd/provision` prints the client token and the generated owner password
once. It pauses the client if owner seeding fails, so an active ownerless
tenant is not left behind. A platform tenant (no project folder, shared
`public` schema) uses `--platform`:

```bash
go run ./cmd/provision --platform --slug mail --name "Mail"
```

A platform tenant has no project staff provider, so `cmd/provision` rejects
`--owner-email` for it; there is no project user table to seed.

The lower-level path is still available:

```bash
go run ./cmd/tenant create --slug warung-sari --name "Warung Sari"
go run ./cmd/tenant list
go run ./cmd/tenant patch --tenant warung-sari --status paused
go run ./cmd/tenant usage --tenant warung-sari
```

The admin API rejects a `project_*` schema unless the folder exists, the
folder's `project.json` matches the schema, and the project ledger is
complete. `--platform` selects `public`; a project slug with a folder cannot
be created as a platform tenant.

If the project uses the generic records feature, its `0001_init.sql` must
create `tenant_records` in the project schema. If it has a custom agent, add
`projects/<slug>/agent/` and run `go generate ./...` before deploying.
`project.json.features` is the default entitlement for a new tenant; the
compiled project registry must also know each name. Set
`"strict_features": true` when the list is also a **minimum** entitlement.
Centrum does: `migrate check`, boot audit, and tenant reload then fail if an
active tenant is missing any declared feature. This is the guard for a new
feature that must be backfilled to every existing tenant at the same time as
the code. Projects that intentionally support per-tenant feature subsets
leave it false.

A project's business tables live in its own schema; its frontend uses
`/v1/p/<slug>/...`. `/v1/{vertical}` is platform-only. Centrum's frontend is
on `/v1/p/centrum/...`, and the old `/v1/sports/...` alias is gone.

---

## 8c. Tenant hygiene

Production is intentionally single-tenant for the client plane: `centrum`.
The paused `dfd-agency` row is retained only because its `frontend_origins`
entry powers CORS for the live DFD Agency site.

Demo/test tenants left behind by local integration runs are removed with:

```bash
psql "$DATABASE_ADMIN_URL" -f scripts/prune-demo-tenants.sql
```

The script keeps `centrum` and `dfd-agency`, deletes every other
`tenant_id` from every table in `public` and every `project_*` schema
(including orphan rows such as `tool-test`), then deletes the extra
`clients` rows and their `project_migrations` entries. It does **not** drop
project schemas; decommissioning a project is a separate export-then-drop
step.

Never run the DB-backed integration suite against production. Tests read
`TEST_DATABASE_*` only and `make test` refuses a remote host. Every local run
creates `agents_proxy_test_<timestamp>_<random>`, applies the embedded chain,
and drops it with `WITH (FORCE)` on exit. `TEST_KEEP_DB=1` keeps the database
for inspection. Redis DB 15 is reserved for tests; CI uses the same runner.

Benchmark runs use the same isolation with `scripts/bench.sh`: a fresh
`agents_proxy_bench_*` database, Redis DB 14, seeded Centrum data, and
pprof/DB/Redis evidence under `.tmp/bench/<timestamp>/`. No benchmark ever
points at a shared dev database or the default Redis DB.

---

## 9. Schema Migrations

### Production deploy gate

`deploy.yml` is the only path that can move the production alias. It runs
after a successful CI run on `main`:

1. `go run ./cmd/migrate check --phase expand` against production
   (read-only). Pending expand migrations, checksum drift, unknown features,
   an active project tenant with an empty entitlement, or a strict-feature
   tenant missing a declared feature fail the job before any build is staged.
   Contract migration 111 is intentionally deferred until after code deploy.
2. `vercel build --prod`, then `vercel deploy --prebuilt --prod
   --skip-domain`. The alias still points at the previous deployment.
3. `cmd/smoke` against the staged URL: exact version match, Centrum public
   facilities/availability/pricing, unauthenticated records 401, CORS
   preflight, and the retired `/v1/sports` alias 404.
4. The Vercel REST API promotes the staged deployment
   (`POST /v10/projects/{projectId}/promote/{deploymentId}`);
   `cmd/smoke` runs again on the production alias. The workflow captures the
   currently aliased deployment first; a failure after promotion promotes that
   previous deployment back with the same API and verifies the old version
   serves. The captured target must be at or above the active schema's
   compatibility floor; never restore a pre-MFA or pre-111 binary after the
   contract phase.

The Vercel CLI is pinned to `66.6.0` for pull/build/deploy. Promotion and
rollback use the REST API on purpose: CLI 66.6.0's scoped-token preflight
calls the user endpoint and fails with `User not found`, even when the
project-scoped token can build and stage the project. The API endpoint is
project-scoped and accepts the same token. If a future CLI fixes scoped-token
preflight, the API path is still the smaller surface and should stay.

The workflow never applies DDL. Merge a migration-only PR, run
`db-migrate` with `apply`, then merge the code. A code deploy whose target
database is not already clean fails closed. GitHub Free has no required
reviewers; the `production` environment branch policy and the main-only job
condition are the gate.

Required GitHub configuration:

* Environment `production` secret: `VERCEL_TOKEN` (project-scoped is enough
  because promotion uses the REST API).
* Environment `production` secret: `PROD_SCHEMA_READER_URL` (read-only
  `schema_reader`, used by `schema-check` and the deploy hard gate).
* Environment `production` secret: `PROD_DATABASE_ADMIN_URL` (write-capable,
  used only by `db-migrate`).
* Environment `production` secret: `VERCEL_AUTOMATION_BYPASS_SECRET` — required
  here because deployment protection blocks the staged URL.
* Repository/environment variables: `VERCEL_ORG_ID`,
  `VERCEL_PROJECT_ID`, `PROD_DB_REF`, and `MIN_COMPATIBLE_SHA` (the oldest
  binary allowed to roll back after a contract migration).

A manual Vercel dashboard redeploy bypasses this workflow. Treat it as
break-glass only: run `go run ./cmd/migrate check` against production first,
and record why in the incident/change note.

Run the controlled rollback drill after changing promotion/rollback code or
before relying on the failure path:

```bash
gh workflow run rollback-drill.yml --ref main -f confirm=ROLLBACK-DRILL
```

It promotes the previous READY deployment, checks `/healthz` and smoke,
restores the original deployment, and verifies again. It requires the
`production` environment and `VERCEL_TOKEN`/`VERCEL_PROJECT_ID`.

Run the staged-deployment cleanup drill after changing the failure path:

```bash
gh workflow run cleanup-drill.yml --ref main -f confirm=CLEANUP-DRILL
```

It builds a production-target deployment without aliasing it, smokes it,
deletes it through `DELETE /v13/deployments/{id}`, and requires a subsequent
GET to return 404. A failure leaves the deployment unaliased and the workflow
tries the cleanup again.

`go run ./cmd/migrate apply --phase all` applies every platform migration,
then each project's `projects/<slug>/migrations/*.sql`. Production uses
`--phase expand` for the rolling release and `--phase contract` only after all
old instances are drained.

On Vercel `RUN_MIGRATIONS=false` (and is forced false): cold starts must not
replay the ledger, and a preview must never run DDL. Production migrations run
through the manual `db-migrate` GitHub workflow, gated by the `production`
Environment; it always checks out `main` and runs the same command against the
admin DSN. The Environment is restricted to protected branches (main).
GitHub Free does not support required reviewers; on a plan that does, add
them. The workflow itself also refuses to run from any ref other than main.
`PROD_DATABASE_ADMIN_URL` must live only in the `production` Environment (or
a separate deploy-only repository/secret manager). GitHub Free does not make
environment labels a secret boundary; on Free, the safest practical option is
a separate private repository containing only the deployment workflows and
secrets. `schema-check` no longer uses the admin DSN — it uses the read-only
`PROD_SCHEMA_READER_URL`.
Production email DNS must publish Resend SPF, DKIM and DMARC before
`SIGNUP_ENABLED` or superadmin OTP login is enabled.

**Release order matters.** Migrations are split into `expand`, `contract`,
and `all` phases. Fresh databases and final verification use `all`.

For the 099–111 security release:

1. Ship the backward-compatible DFD frontend.
2. Run `db-migrate.yml` with `command=apply`, `phase=expand` (099–110).
3. Provision `auth_runtime` and the other exact serving roles; deploy the new
   backend. The deploy gate checks the expand phase.
4. Verify authenticated admin, agency, staff/MFA, quota, report, and approval
   paths.
5. Drain every old backend instance, then run `db-migrate.yml` with
   `command=apply`, `phase=contract` (111). Run an all-phase check.

The default manual `db-migrate` command is now read-only `status`; `apply`
must be selected explicitly. A contract-phase apply verifies the complete
ledger afterward.

**Exception — fail-closed RLS policies (085/086).** These migrations make
ADK sessions and usage inserts require `app.tenant_id` / `app.client_id`.
The old binary does not set those GUCs, so deploy the new binary first, wait
for `/healthz` to report the new version, then run `db-migrate apply`. The
new binary works under the old permissive policies during that window; the
reverse order would break live traffic.

**Migration 087 (admin audit).** Apply `087_admin_audit_log.sql` before the
binary that writes audit rows: the middleware fails closed without the table.
The migration is additive and safe with the old binary, so it is the one
schema change that goes before its code.

The schema-clone/auth release follows the expand/contract order:

1. Apply `077`–`079` and Centrum `0004`/`0006`. The auth functions keep the
   same signatures, so the old binary stays compatible; sessions are copied
   into `public.staff_sessions`.
2. Deploy the binary. It stops writing `clients.project_key`, uses
   `public.staff_sessions` in the janitor, and resolves the tenant schema for
   auth and money summaries.
3. Apply `080` and Centrum `0005`. They remove the dead `project_key` column
   and the legacy `project_centrum.sports_sessions` table. Do this only after
   the new binary is live.

The staff-auth ownership release is additive first:

1. Apply `081_staff_sessions_generic.sql`. It adds
   `private.staff_session_create(tenant, user, hash, expiry)` and
   `private.staff_session_resolve(hash)`. The old `login_user` /
   `create_session` / `session_user` functions stay, so the previous binary
   keeps working and live sessions survive.
2. Deploy the binary. `internal/authapi` now uses the provider registry; the
   Centrum provider reads `sports_users` through `tenantdb` with RLS. Login no
   longer scans every project.
3. After the stability window, apply Centrum `0010_contract_legacy_auth.sql`.
   It drops the three old functions, revokes `auth_definer`'s
   `project_centrum` access, and grants only `clients (tenant_id, status)`.
   Keep those two columns: `staff_session_create` still validates that the
   tenant is active. Do this only when no pre-081 binary can still serve
   traffic.

The project-data contract follows the same pattern. Centrum `0007`/`0008`
move staff payments and the money summary into the project schema; deploy the
binary first, then apply:

1. `0009_contract_staff_payments.sql` copies any rows written to
   `public.agent_staff_payments` after `0007` into
   `project_centrum.sports_staff_payments`, verifies none are missing, then
   drops the public table.
2. `0011_contract_range_summary.sql` drops `private.range_summary`; it then
   retires `money_reader` with `DROP OWNED BY money_reader` +
   `DROP ROLE money_reader`, guarded so an unexpected owned object aborts the
   migration instead of being silently dropped.
3. `migrate check` must stay clean; the daily `schema-check` is the proof.

The contract migrations are deliberately at the end of Centrum's project
chain, not in the platform chain. `MigrateAll` applies platform migrations
first, and Centrum `0004`/`0006` recreate the legacy auth functions, grants,
and role. Cleanup has to run after `0008` so a fresh database reaches the same
final state as an upgraded one.

**Route contract.** The project-owned vertical alias is retired. Centrum is
reachable only under `/v1/p/centrum/...`; `/v1/{vertical}` mounts platform
tenants only. The `LEGACY_PROJECT_ROUTES` flag, `RegisterLegacyProject`, and
the frontend `NEXT_PUBLIC_PROXY_PREFIX` rollback switch are removed. Verify
`/v1/sports/facilities` is 404 and `/v1/p/centrum/facilities` is 200 after a
deploy.

The contract release and the route retirement were applied to staging and
production on 2026-11-23.

Both ledgers store a SHA-256 checksum. An applied file that changed after
application fails the migration with a clear error; add a new migration
instead. Platform rows are in `public.schema_migrations`; project rows are in
`public.project_migrations` (scoped by `project_slug`) and now carry
`db_schema`, the schema the version was applied to. A project that changes
its `project.json` schema fails loudly instead of skipping every recorded
migration in a new, empty schema.

### Inspecting without writing

The same command has three read-only modes. They run inside a `READ ONLY`
transaction and never create the ledger tables, so they are safe against
production:

```bash
go run ./cmd/migrate status   # every file: applied, pending, drift, missing
go run ./cmd/migrate check    # exit 1 unless everything is applied and unchanged
go run ./cmd/migrate plan     # only what apply would still run
```

Add `--json` for CI. The `db-migrate` workflow exposes the same modes through
its `command` input (`status` is the safe default; `apply` must be selected explicitly). `check` also fails when:

* `clients.db_schema` disagrees with a project's `project.json`;
* the partial unique index `clients_project_schema_key` is missing;
* two projects claim the same slug or schema, or two clients share a
  `project_*` schema;
* a client points at a `project_*` schema that no project folder declares;
* the ledger contains a project folder that disappeared from the build;
* a table in any project schema is missing `ENABLE+FORCE RLS`.

The `schema-check` workflow runs the read-only expand-phase check daily; an
applied contract migration is still checksum/drift verified. Tests use
`internal/dbtest` to clone a tenant schema; no feature test may query
`project_centrum` directly (`scripts/lint-tests.sh`).

The runner takes `pg_advisory_xact_lock(734561)` for platform migrations and
`734562` per project. On Vercel, `RUN_MIGRATIONS=false`; production applies
DDL only through the workflow above.

To add a platform migration: drop `internal/db/migrations/0XX_name.sql`.
To add a project migration: drop `projects/<slug>/migrations/000X_name.sql`
and set that project's `schema` in `project.json`. Sort order is lexical.
Project schemas must match `project_<slug>`; `public` is reserved for the
legacy platform tenant (dfd-agency), which owns no project folder.

Production and staging run PostgreSQL 17. CI and `docker-compose.yml` use
`postgres:17-alpine` so a migration cannot pass on an older server and fail
in production.

**Phase 4 note:** migrations `007`–`010` (sports vertical, now in `project_centrum` via Centrum `0001`) create custom tables with RLS. Migration `008` runs `CREATE EXTENSION btree_gist` (needs superuser) — migrations run on the admin pool, so this is fine. The booking exclusion constraint (`tsrange`, NOT `tstzrange` — see ARCHITECTURE §3) prevents double-bookings at the DB level; a concurrent double-book surfaces as HTTP `409 slot already booked`.

---

## 9a. Backup and recovery

`backup.yml` runs every 2 hours at two offsets, dumps through
`ops/backup.sh`, and restores the dump into a scratch `postgres:17` in the
same workflow. Retention depends on storage mode: with the S3 bucket
configured, dumps are age-encrypted offsite (7-day retention); in
artifact-only fallback mode the encrypted GitHub artifact is retained
90 days and is not a long-term backup. See `ops/BACKUP.md` for both modes.

* **RPO:** up to 2 hours when the scheduler runs; GitHub's scheduler is
  best-effort and can be delayed or skipped. The free Supabase plan has no
  PITR (`pitr_enabled=false`); the logical dump is the recovery point.
  Supabase PITR is available as a paid add-on and is intentionally not
  enabled on the free plan.
* **RTO:** pre-create the roles with `scripts/restore-roles.sql`, install
  `btree_gist`, restore the newest artifact, then verify as `app_runtime`
  (the workflow does exactly this and asserts non-zero platform and project
  rows). The dump carries both migration ledgers, so applying the chain is
  unnecessary and would be a no-op.
* **Scope:** the dump includes platform and project schemas plus ownership
  and ACLs. Roles are cluster-level and are pre-created by the restore
  script; hosted extensions (`pg_cron`, `pg_net`) are recreated by the host.
* **Free-plan guard:** `smoke.yml` checks the latest successful backup every
  30 minutes. If it is older than 4 hours, it triggers a replacement
  `backup.yml` run and opens/updates the `[prod-alert]` issue. The run's
  failure is visible even when GitHub's scheduler skipped a run. PITR is the
  only guaranteed tighter RPO and remains out of scope on the free plan.

Do not restore production data into staging. Staging is synthetic.

### Performance guard

`perf-guard.yml` runs daily at 03:20 UTC (and on demand) against the public
production routes at 0.2 RPS. It enforces runner-specific regression ceilings
(health ≤ 500 ms, public reads ≤ 600 ms) because GitHub’s US runner crosses
the Pacific to `sin1`; it is a gross-regression guard, not the absolute
same-region SLO measurement. A violation opens or updates the `[perf-alert]`
issue.

### Traffic-derived SLOs (staff / admin / agent / public)

Public probes cannot measure staff, admin, or agent paths: those need
credentials and spend LLM money, so a synthetic probe would be either
impossible or dishonest. Instead the server aggregates **real traffic**:

- Every matched request increments an in-process histogram
  (`internal/slo`), classified by surface (`internal/middleware/slo_class.go`):
  `public`, `staff`, `admin`, `agent`, `chat`, `other`. `/healthz` is excluded.
- Every 5 minutes (and on shutdown) the buckets flush to Redis with one
  EVAL per class with traffic: `slo:<class>:<5-min-bucket>`, 2 h TTL.
  The flush is detached and best-effort; a lost window on process freeze
  affects statistics only, never user data.
- `GET /v1/admin/slo?window=60` (admin key) merges the window and returns
  p50/p95/p99 per class. It is **server-observed** (middleware time,
  excluding edge/network) and marked approximate (5 ms–10 s buckets).

Honesty rules enforced in code:

- Below 20 samples a class reports `insufficient`, never a guessed p95.
  A low-volume tenant will legitimately read insufficient for staff/admin.
- `agent` and `chat` are provider-bound: percentiles are reported but never
  `breach`, because the LLM dominates their latency.
- `public` target 300 ms, `staff` 500 ms, `admin` 400 ms, `other` 500 ms —
  server-observed regression ceilings, not published client-observed SLOs.

`slo-burn.yml` checks the endpoint hourly and opens/updates the
`[slo-alert]` issue on a breach. It requires the production admin key as the
`ADMIN_API_KEY` secret in the `production` GitHub Environment; without it the
job FAILS (a silently-green SLO check is worse than none).

Every response carries `X-Instance-Id` (process-boot identity) and
`Server-Timing: app;dur=<ms>` (application time to first response byte).
`cmd/bench` records network time, server time, and first-seen-instance cold
vs warm p95 separately; this is how the production tail is classified.

### Agency telemetry (admin dashboard → Telemetry)

One shared surface, no per-project code (`internal/agency/telemetry`).
Projects auto-appear: every `project_%` schema with a `tenant_records` table
is one card, so adding `projects/<slug>/` + provisioning is all it takes.
SUPERADMIN-only, same guard as `/dashboard` and `/audit`:

- `GET /api/v1/telemetry/overview` — platform health (db/redis) + one card
  per project (DFD agency metrics, proxy records counts, hosting, audit 24h).
  One unreadable schema reports `degraded` on its own card, never 500s the
  whole overview.
- `GET /api/v1/telemetry/projects/{slug}?days=30` (7–90) — gap-filled daily
  series (orders, leads, revenue paid, audit, backend requests/errors) from
  source history, so 30-day graphs work from day one. Each hit upserts today
  into `public.telemetry_daily` (migration 115); request counts/buckets
  accumulate there going forward.
- `GET /api/v1/telemetry/projects/{slug}/requests?limit=50` — the per-project
  request log: live in-process tail (any status, this instance) merged with
  durable 5xx samples from `public.telemetry_events` (migration 116, 90-day
  retention). Paths are redacted before storage.
- `GET /api/v1/telemetry/slo?window=60[&project=slug]` — SLO histograms from
  the shared Redis. The middleware classifies by project
  (`SLOProjectClass`: `/v1/p/<slug>` plus the agency plane as `dfd-agency`),
  so per-project latency is real backend traffic. Page views never reach the
  backend — visitor analytics belong to Vercel Analytics / the visit beacon.

The old `/admin/logs` page now redirects to `/admin/telemetry` (audit is a
tab there). An empty audit table is normal on a fresh DB — audit rows are
written on mutating admin ops only.

Public facilities/pricing GETs are edge-cacheable for 10 seconds and
availability for 2 seconds via `Vercel-CDN-Cache-Control`; browser caching
stays `no-store`. Only the unauthenticated public identity sets those
headers. Use `cmd/bench -cache-bust` (or `BENCH_CACHE_BUST=1`) when measuring
the origin, and leave it off when measuring the edge. `x-vercel-cache: HIT`
samples are reported separately and excluded from cold/warm origin stats.

---

**RLS rule (added 2026-11-30 after two production incidents):** never enable
RLS on any `public.*` agency table from the Supabase dashboard — not even
"just to look". With no policy for the runtime roles, every write 500s while
reads silently return empty. The 114/117/118 repair migrations exist because
this happened three times. If row-level isolation is ever wanted, it must
ship as a migration with permissive policies plus regression coverage.

## 10. Performance & Capacity

- **Latency targets:** p95 `<100ms` on cache hit, p99 `<500ms` on LLM call (provider-dominated).
- **DB pool:** `MinConns 2, MaxConns 20` per replica. If you see `conn busy` in logs, scale horizontally.
- **Redis hot keys:** `ck:{hash}` (60s TTL) + `rl:{id}:{min}` (60s TTL). Quota Redis values are short-lived rebuildable snapshots; PostgreSQL reservations and usage rows are authoritative. On Redis 8 with `allkeys-lru`, 75% `maxmemory` is the recommended ceiling.

---

## 11. Security Audit Checklist

- [x] `subtle.ConstantTimeCompare` on token + admin key (auth/tokens.go)
- [x] `pgx` parameterized (`$1,$2`) — no `fmt.Sprintf` into SQL anywhere
- [x] RLS on `tenant_records` with `FORCE ROW LEVEL SECURITY` + RESTRICTIVE-style predicate (migration 002)
- [x] Every project table `ENABLE+FORCE RLS`, audited by `migrate check`
- [x] `clients.db_schema` constrained to `public` or `project_*`; partial unique index prevents duplicate ownership
- [x] Staging/production DB identity pinned with `EXPECTED_DB_REF`
- [x] slog redaction: `Authorization` + any `*password*` / `*secret*` keys → `[REDACTED]`
- [x] Sentry BeforeSend: same redaction
- [x] Rate limit + quota
- [x] Staff-login per-account rate limit + lockout (`authapi`, Redis; degrades to a per-process bucket on cache outage)
- [x] Outbound Web Push endpoint allowlist (`internal/pushsafe`; enforced on subscribe and send)
- [x] Admin audit trail (`087_admin_audit_log.sql`; pre-insert, key fingerprint, no request bodies)
- [x] Report capability tokens redacted from logs, Sentry breadcrumbs, and panic reports
- [x] One caller-IP trust boundary (`internal/requestip`) for platform and agency rate limits, history, and audit rows
- [x] Agency public-write limiter is Redis-backed (serverless instances do not share memory)
- [x] Agency session cookies are `Secure` on staging and Vercel preview
- [x] `Server{ReadHeaderTimeout: 5s, ReadTimeout: 10s, IdleTimeout: 120s}`
- [x] `govulncheck` in CI

### Login lockout and admin audit operations

- A locked staff account returns `429` with `Retry-After`; it unlocks
  automatically after `LOGIN_LOCKOUT_MINUTES`. To release one immediately,
  delete `auth:login:fail:<sha256(tenant + NUL + email)>` and the matching
  `auth:login:rate:*` bucket from Redis. The raw email is never a Redis key.
- Project verticals are fixed by `project.json`; admin PATCH rejects a
  vertical change. A platform tenant's vertical may change only if every
  existing feature remains valid for the new vertical.
- `clients.features` is the live entitlement for every identity, including
  public landing reads. An active project tenant must carry an explicit list;
  `migrate check` fails on an empty one. Apply the entitlement backfill before
  deploying a gate that starts enforcing it.
- Admin actions are recorded in `public.admin_audit_log` (owner-only). Inspect
  with:
  `select occurred_at, actor, action, target, status from admin_audit_log order by id desc limit 50;`
  The table is append-only except status/duration completion and owner-only
  retention. `ops/retention.sql` installs the 365-day purge schedule.

---

## 12. When You Need to Change Things

| You want to… | Touch |
|---|---|
| Add a new vertical | `internal/agentconfig/config.go` — append one string to `AllowedVerticals` (the feature builder re-exports it) |
| Add a new business field | nothing — it's all in `payload` jsonb |
| Add a new admin endpoint | `internal/api/admin.go` (proxy) or `internal/agency/admin/` (agency plane) |
| Add an agency endpoint | handler in `internal/agency/<domain>/` + route in its `RegisterRoutes` (chi) |
| Change rate limit | `RATE_LIMIT_PER_MINUTE` env (proxy); `ratelimit.NewRateLimiter` in `internal/agency/router.go` (agency writes) |
| Add a Sentry env var | `internal/config/config.go` + `internal/sentry/sentry.go` |
| Add a migration | new file in `internal/db/migrations/`, never edit applied ones |
| Change the LLM provider | `LLM_BASE_URL` + `LLM_API_KEY` + `LLM_MODEL` env |

---

## 13. Open ops todos

- **Required reviewer (salvaged from the archived November hardening
  tracker, deleted in `docs/stale-cleanup`):** GitHub Free does not
  support required reviewers (see §11 above) — this todo only becomes
  actionable on a paid plan, and then needs a GitHub Team plus a
  second trusted person so the sole maintainer is not locked out
  (originally in `docs/archive/HARDENING-2026-11.md`, "Remaining ops
  backlog" / "Accepted residual / follow-up", at commits before the
  cleanup).
- **DFD origin domain (salvaged from the same tracker, verify before
  acting — November snapshot):** `dfdagency.com` was parked at
  Afternic and `api.dfdagency.com` had no A/CNAME/TLS; needs the
  domain owner. The live host is `dfdagency.vercel.app`.
- **Perf manual residuals (salvaged from `PERF-BASELINE-2026-11`, also
  deleted there):** Upstash region read (covered in
  `ops/RUNBOOK-vercel.md`), `ADMIN_API_KEY` as a deploy secret,
  dfdagency streaming behaviour, distributed saturation test. Frozen
  probe artifacts themselves stay in git history only.

---

## 14. D'Blessing Kost agent enablement (property vertical)

The dblessing staff AI chat (`/v1/agent/chat`, frontend `/app/ai` +
header popover) needs, on the AgentsProxy side:

- `LLM_API_KEY` (+ `LLM_BASE_URL`/`LLM_MODEL`) set — the single
  shared agent key; without it every chat turn fails at the provider.
- The dblessing row in `clients` active, `vertical='property'`, with
  `monthly_quota_tokens` > 0 (quota exhaustion surfaces to staff as a
  429; the frontend copy points here).
- `projects/dblessing/project.json` `agent.enabled: true` (already).
- Staff sessions only: `/v1/agent/chat` 403s penyewa sessions by
  design; owner sees all dblessing tools, pegawai only the
  `pegawai: true` subset (roles matrix test:
  `projects/dblessing/agent/tools/room_counts_test.go`).

Reminder emails additionally need a verified Resend sending domain
(`RESEND_API_KEY` + `EMAIL_FROM`); until configured, the reminder
generator honestly records `skipped_not_configured` in
`dblessing_reminder_sends` and sends nothing. Payment-proof uploads
need `SUPABASE_URL`/`SUPABASE_STORAGE_KEY` (bucket name defaults to
`PROOFS_BUCKET=dblessing-proofs` when unset) - and the bucket must be
PRE-CREATED and private in that Supabase project. Missing env vars
make uploads/claims return `503` ("bukti pembayaran belum
dikonfigurasi"); env set but bucket missing makes the storage PUT fail
and returns `502` ("storage unavailable"). Both block the tenant claim
flow. Verify the bucket exists and is private:

```sql
SELECT id, name, public FROM storage.buckets WHERE name = 'dblessing-proofs';
-- expect exactly one row with public = false
```

Google sign-in for the kos needs its OWN audience:
`DBLESSING_GOOGLE_CLIENT_ID` must equal the frontend's
`NEXT_PUBLIC_GOOGLE_CLIENT_ID`. Empty silently falls back to the
agency `GOOGLE_CLIENT_ID` audience - do not ship prod that way.

Reminder-email CTA links use `DBLESSING_FRONTEND_URL` (public kos
frontend origin, no path). It falls back to `FRONTEND_URL` for
single-frontend deploys; when one backend fronts both the agency
and the kos, set the dedicated var - one var cannot name two prod
frontends. Production loopback values are dropped to empty (CTA
omitted) rather than mailed to tenants. Any backend env change
needs a backend redeploy/restart to take effect; frontend
`NEXT_PUBLIC_*` changes need a frontend rebuild.

### M6 activation (scheduled reminders, push, receipts)

All M6 surfaces are dark-first: with no new env/secrets set, behavior
is unchanged from M5 (manual reminder runs, inbox-only notifications).
Enable in this order, per environment:

1. **Scheduled reminders** (daily 07:00 WIB, no owner action needed):
   generate 64 hex chars; set backend env `SCHEDULED_WORKER_TOKEN`
   (must differ from `REPORT_WORKER_TOKEN` — boot enforces distinctness
   + min length + no placeholders); create Vault secrets
   `scheduled_worker_url` (backend origin, bare HTTPS, no path) and
   `scheduled_worker_token` (same value); apply
   `ops/schedule-dblessing-reminders.sql`, then verify (below) and
   send one manual curl.
   Pre-flight first: exactly one active `clients` row with
   `db_schema='project_dblessing'`, `tenant_id='dblessing'`, features
   containing `reminders`. Health check: a daily `reminder.run` audit
   row with `actor_role='system'` in `dblessing_audit_log` — alert if
   absent >25h (filter system actor or manual runs mask failures).
   Enabling prod scheduling is the kos owner's call.
   Verify script caveat: `ops/verify-schedule-dblessing-reminders.sql`
   exercises a STUBBED copy inside a rolled-back transaction - it is
   a local/scratch rehearsal only (it would fail against a real
   Supabase DB where the stub tables already exist) and proves
   nothing about the installed job. Prod checks instead (copy-paste):

   ```sql
   -- 1. Pre-flight: exactly one active clients row, property vertical,
   --    project_dblessing schema, 'reminders' enabled.
   SELECT tenant_id, status, vertical, db_schema, features
     FROM clients WHERE tenant_id = 'dblessing';
   -- expect: status='active', vertical='property',
   --         db_schema='project_dblessing', 'reminders' = ANY(features)

   -- 2. Installed cron job + function + Vault secret names.
   SELECT jobname, schedule, active FROM cron.job WHERE jobname LIKE '%dblessing%';
   SELECT proname FROM pg_proc WHERE proname = 'tick_dblessing_reminders';
   SELECT name FROM vault.secrets
    WHERE name IN ('scheduled_worker_url', 'scheduled_worker_token');
   -- expect: one daily job (active), one function, two secret names

   -- 3. Manual trigger (replace origin; token = SCHEDULED_WORKER_TOKEN).
   --    Empty token env -> 503; wrong token -> 401; success -> 200.
   -- curl -sS -X POST -H "X-Scheduled-Worker-Token: $SCHEDULED_WORKER_TOKEN" \
   --   https://<backend-origin>/v1/internal/scheduled/dblessing/reminders

   -- 4. pg_net delivery log (latest first; column set depends on
   --    pg_net version - inspect with \d net._http_response if needed).
   SELECT id, status_code, created FROM net._http_response
    ORDER BY created DESC LIMIT 5;

   -- 5. Freshness alert source: last system reminder run.
   SELECT created_at, actor_role, after_data
     FROM project_dblessing.dblessing_audit_log
    WHERE action = 'reminder.run' AND actor_role = 'system'
    ORDER BY created_at DESC LIMIT 5;
   -- alert if the newest row is older than ~25h
   ```
2. **Web Push** (tenant + staff phone pings for inbox notifications;
   inbox rows remain the source of truth, push is best-effort):
   one VAPID pair for the platform. Backend `.env`: `VAPID_PUBLIC_KEY`,
   `VAPID_PRIVATE_KEY`, `VAPID_SUBJECT`; DBlessingKost build env:
   `NEXT_PUBLIC_VAPID_PUBLIC_KEY` = the matching public half — it is
   build-time, so changing it needs a frontend redeploy. The generic
   Edge-function runbook (`ops/RUNBOOK-delivery.md`) is the Centrum
   agent-reminder path, NOT dblessing's: dblessing push goes through
   the Go `projecthooks.PushSender` installed in `cmd/server/main.go`.
   Verify: toggle the bell as staff and as penyewa, then
   `select tenant_id, user_ref, last_used_at from push_subscriptions`.
3. **PDF receipts** need no env: `GET /payments/{id}/receipt` renders
   on demand (confirmed payments only; staff any, penyewa own).
   Whole-invoice PDFs likewise: `GET /invoices/{id}/pdf` (any status;
   staff any, penyewa own). Neither is an env-gated surface.

M8 note: staff-chat mutating tools run a two-step confirmation
(pending-action token in Redis, 5-min TTL, args+tool+turn bound —
see `internal/adkrunner/confirm.go`). The confirmer needs Redis;
production always has it (boot fatals without). A Redis-less boot
falls back to an in-process store with a loud warning (tokens do
not survive restart or cross instances — dev/test only).

### Live E2E harness (pre-activation check)

`DBlessingKost/scripts/e2e-live.mjs` (90 assertions, no npm script —
invoke directly with `node`) runs against a live backend + production
frontend build. Fresh-DB recipe:

1. Create a throwaway database and boot the backend against it
   (`DATABASE_URL`/`DATABASE_ADMIN_URL`/`PLATFORM_DATABASE_URL`/
   `AUTH_DATABASE_URL`/`AGENCY_DATABASE_URL` + `REDIS_URL`,
   `ENV=development`, `RUN_MIGRATIONS=true`, `PORT=8080`,
   `DBLESSING_FRONTEND_URL=http://127.0.0.1:3100`, `LLM_API_KEY`
   set but `LLM_BASE_URL` pointed at a dead port so agent chat fails
   fast, `SUPABASE_URL` at a local stub and `SUPABASE_STORAGE_KEY` a
   long dummy, `SCHEDULED_WORKER_TOKEN` unset). Migrations auto-apply.
2. Insert the tenant row, then seed demo data:
   `INSERT INTO clients (name, tenant_id, token_hash, monthly_quota_tokens, status, vertical, features, db_schema) VALUES ('DBlEjessing E2E','dblessing',<sha256 of e2e-client-token>,1000000,'active','property',ARRAY['records','settings','users','pricing','availability','facilities','leads','rooms','tenants','invoices','payments','moves','complaints','announcements','cameras','notifications','closings','reminders'],'project_dblessing') ON CONFLICT (tenant_id) DO UPDATE SET token_hash=EXCLUDED.token_hash, status='active';`
   followed by `PGOPTIONS="-c dblessing.demo_seed=1" psql "$DATABASE_ADMIN_URL" -v ON_ERROR_STOP=1 -f ops/seed-dblessing-demo.sql`.
3. Start a tiny storage stub on `:4577` (any server returning
   `200 {Key}` for PUT and `200 {}` for DELETE covers upload+cleanup)
   and the frontend: `NEXT_PUBLIC_PROXY_URL=http://127.0.0.1:8080
   NEXT_PUBLIC_TENANT_ID=dblessing npm run build && npx next start -p 3100`.
4. `cd DBlessingKost && E2E_API_URL=http://127.0.0.1:8080 E2E_BASE_URL=http://127.0.0.1:3100 E2E_CLIENT_TOKEN=e2e-client-token E2E_OWNER_EMAIL=demo-owner@dblessing.demo E2E_OWNER_PASSWORD=demo-owner-123 node scripts/e2e-live.mjs`
   (the harness backs off on the server's 60/min rate limit and
   caches login tokens; a clean run is ~3 minutes).

Pre-activation only: with `SCHEDULED_WORKER_TOKEN` set the scheduled
checks legitimately see 401 instead of 503, and a configured LLM makes
the agent-chat probe return something other than the graceful 502.
Re-run the harness after any change to money paths, reminders, or auth.
