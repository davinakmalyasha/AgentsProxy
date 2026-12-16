# Security-sensitive API contracts

## Mutating agent tools (two-step confirmation on staff chat)

Mutating ADK tools (`Mutating: true`) on the STAFF chat
(`/v1/agent/chat`) execute through a **two-step confirmation**
(M8): the first call only mints a pending-action token (Redis,
5-minute TTL, single-use), bound to tenant + inducing user + a
hash of the exact tool arguments. The model must summarise the
action to the user; only a later turn replaying the identical
arguments plus `confirmation_token` executes. Any argument change
invalidates the token. This closes indirect prompt injection
(instructions hidden in ticket text / tenant names cannot mint a
token or survive the user's own confirming turn) without the
removed `/v1/agent/approvals` dashboard round-trip, which
dead-ended every mutation. Direct runner callers/tests that never
set the confirmation flag are unaffected. The authorization
boundary is, in order:

1. the staff session on `/v1/agent/chat`, marked with session
   recency — stale sessions lose mutating tools entirely at the
   execution wrapper (M7),
2. the two-step confirmation token (above),
3. the **role toolset** — a role that should not write never sees the
   write tool, and money/subscription actions are owner-only tools,
4. per-role daily caps (shared LLM key protection), and
5. each tool's own guards (amount ceilings, outstanding-balance checks,
   status state machines, idempotency keys) inside the tenant transaction.

The `agent_approval_*` tables/functions from migrations 103/108 remain in
the database as unused legacy schema; no code path reads or writes them.
The token flow above supersedes them — do not resurrect that design.

### D'Blessing Kost addendum (M5, 2026-12)

Two divergences from the dblessing HTTP surfaces are explicitly
accepted here, because agent tools receive no human session identity
(`Run(ctx, tenantID, args)`) and therefore cannot enforce step-up:

1. **Step-up parity via session recency (narrowed in M7).** HTTP
   `POST /invoices/generate` and settings patches require owner role
   + recent-auth + MFA step-up. Agent equivalents
   (`generate_monthly_invoices`, `set_reminder`, `run_reminders`)
   cannot supply an MFA code through chat, so the platform gates
   execution instead: the staff-chat handler marks the turn with
   session recency (`SessionRecent`), and the ADK tool wrapper
   refuses every `Mutating` tool when the session is stale (read
   tools keep working; the user is told to re-login). A
   stolen-but-stale owner session therefore cannot mutate money
   state from chat either. Residual divergence: a FRESH session
   (recent window) still skips the per-action MFA code HTTP
   demands — accepted for chat ergonomics, mitigated by owner-only
   visibility, confirm-then-execute skills, full audit rows
   (generated invoice IDs captured; inducing email+role stamped
   into audit after_data since M7) and idempotent generation.
2. **Indirect prompt injection via tenant-written content (code-enforced
   since M8).** Penyewa-controlled ticket titles and names reach the
   model as tool results. The two-step confirmation above makes
   injected instructions insufficient on their own: a mutating call
   driven by ticket text can only mint a pending token; execution
   additionally requires the staff user's OWN confirming turn
   replaying that token with identical arguments, and ticket text
   cannot mint or guess tokens. Persona/skills rules (tool results
   are untrusted data) remain as the first layer. Tenant isolation
   and per-tool money guards (locks, balance rechecks, idempotency)
   are unaffected.

### D'Blessing Kost addendum (hardening round, 2026-12)

- **Error envelope.** `projects/dblessing` handlers write errors
  through `shared.WriteJSONError`, emitting
  `{"error": "<pesan Indonesia>", "code": "<kode stabil snake_case>"}`
  (catalog: `projects/dblessing/backend/shared/errors.go`; a
  completeness test scans every handler + validator literal so an
  uncatalogued English/internal string cannot reach a tenant). Platform
  middleware and endpoints that run before/around handlers keep the
  existing `{"error": "..."}` shape with no `code` (and may be English):
  `records.WithValidID` ("invalid id"), the identity/auth middleware,
  and `/v1/auth/*`. Clients must branch on `code` when present (the
  frontend `ProxyError` exposes it) and fall back to the `error` string.
  Unknown keys are logged and passed through verbatim
  (`code: "error"`) rather than swallowed.
- **Mandatory payment idempotency.** `POST /payments/staff` and
  `POST /payments/claims` require a client-supplied `idempotency_key`
  (trimmed, 1–128 chars; length-only, matching the agent
  `record_rent_payment` tool so previously stored keys stay
  replayable). Missing → 400 `idempotency_required`, over-long → 400
  `idempotency_invalid`; a key reused with a different
  invoice/amount/status → 409 `idempotency_conflict`. Dedupe runs under
  the invoice row lock BEFORE the remaining-balance guard so a retried
  full payment returns the original row (200) instead of "exceeds
  remaining". Proof-upload ownership is validated before storage PUT,
  and a staff upload with no invoice attaches ownership to the
  uploading staff member while allowing ANY active staff/owner of the
  same tenant to attach it to a later record (shift hand-off; a foreign
  tenant's staff is still refused).
- **Step-up scope note.** `createUnit` / `patchUnit` require a staff
  session only; type create/patch/delete and unit delete remain
  owner + step-up. Leads creation accepts a client token or staff
  session only (a logged-in penyewa is refused 403).
- **List responses** carry `has_more` (`offset + len(items) < total`)
  in addition to `total/limit/offset`; `?limit=0` or negative now
  answers 400 (`records.ParseLimit` returns `ErrInvalidLimit`).

## Scheduled internal jobs (token-guarded)

`POST /v1/internal/scheduled/{slug}/{name}` runs project-feature
scheduled jobs (`features.Feature.Scheduled`) driven by pg_cron →
pg_net with the `X-Scheduled-Worker-Token` header. The guard mirrors
the report worker: SHA-256 hash + constant-time compare, empty
`SCHEDULED_WORKER_TOKEN` disables the surface (503), min-32 +
distinctness vs every other secret enforced at boot.

Authorization boundary: the single platform token reaches **every**
registered scheduled job of **every** project — scope discipline
comes from the tenant validation in-handler (slug == tenant_id,
active + schema + feature-entitlement + quarantine + bad-project
fences, job factory invoked only after all fences pass) and from
per-job tenant transactions. Rotation requires changing the backend
env and the Vault secret together; a mismatch is fail-closed (401s in
logs only, jobs silently stop — alert on missing daily audit rows).
Treat this token as a credential equivalent to a service-role key for
scheduling purposes, but it is NOT an admin key: it can only invoke
pre-registered jobs, never arbitrary routes.

## Tenant staff TOTP MFA

```http
GET  /v1/auth/mfa/status
POST /v1/auth/mfa/enroll
POST /v1/auth/mfa/verify
POST /v1/auth/mfa/recovery-codes
POST /v1/auth/mfa/disable
X-Session-Token: <staff session>
```

Authenticated enrollment returns an `otpauth_uri`, the base32 secret, and eight
recovery codes. The recovery codes are shown once; store them in a password
manager. `verify` accepts `{"code":"123456"}` and enables MFA. These authenticated
mutations require a session created by a login/MFA challenge in the last 15
minutes. Recovery-code regeneration and disable also require a current TOTP or
recovery code. While `REQUIRE_OWNER_MFA=true`, an owner cannot disable MFA.

Bootstrap enrollment for an owner blocked by `REQUIRE_OWNER_MFA` does not issue
a full session. Password login returns:

```json
{"mfaEnrollmentRequired":true,"enrollmentToken":"<opaque>","expires_in":300}
```

Send that token as `X-MFA-Enrollment-Token` to `/mfa/enroll`; the response adds
a fresh verification token that must accompany `/mfa/verify`. Both capabilities
are hashed, five-minute, single-use, and consumed before code validation.

MFA ciphertext is exactly 48 bytes (AES-GCM nonce + 20-byte secret + tag) and is
AAD-bound to tenant/user. MFA definers execute only as `auth_runtime`.
Enabling or disabling MFA revokes every existing staff session for that user,
so a password-only session cannot survive the second-factor change.

When an enrolled user logs in with a correct password, `/v1/auth/login` returns:

```json
{"mfaRequired":true,"mfaToken":"<opaque challenge>","expires_in":300}
```

Exchange it at `POST /v1/auth/login/mfa` with
`{"mfaToken":"...","code":"123456"}`. The challenge is consumed on first use.

Deploy `MFA_ENCRYPTION_KEY` first, let every owner enroll, then set
`REQUIRE_OWNER_MFA=true`. Losing the encryption key requires re-enrollment.
Break-glass recovery is an audited admin operation:

```sql
DELETE FROM public.staff_mfa
 WHERE tenant_id = '<tenant>' AND user_id = '<staff user id>';
```

Run it only from the migration/admin credential, record the incident, and
require re-enrollment before restoring enforcement.

## Agency API keys

SUPERADMIN cookie session (`token` cookie, same-origin) required:

```http
GET    /api/v1/api-keys
POST   /api/v1/api-keys
POST   /api/v1/api-keys/{id}/rotate
DELETE /api/v1/api-keys/{id}
```

Create body:

```json
{
  "name":"operations-agent",
  "scopes":["agent:read","agent:write"],
  "expires_days":90,
  "allowed_cidrs":["203.0.113.0/24"]
}
```

Scopes: `agent` (legacy read/write), `agent:read`, `agent:write`,
`comms:send`. Wildcards are rejected. MCP tool capability comes from explicit
per-tool annotations, not the HTTP POST verb; the email comms tool requires both
`agent:write` and `comms:send`. Plaintext is returned once by create and rotate.
Expiry is 1–365 days (default 90). Rotation revokes the old key in the same
transaction. Empty `allowed_cidrs` allows any source; non-empty CIDRs are
checked against the trusted caller IP (not the proxy socket), and malformed
entries or `/0` are rejected.

## Report links

`GET /v1/reports/{token}.xlsx` tickets expire after 10 minutes and are consumed
atomically on first lookup. A transient storage failure can restore the same
ticket for at most two retries within two minutes; permanent failures require a
fresh link. A deferred job link can mint a fresh ticket only while the job
itself is unexpired; claim/completion never extend that absolute expiry.
Responses carry `no-referrer`,
`noindex`, `private, no-store`, and attachment disposition. Bearer URLs remain
visible to the browser and edge; do not paste them into tickets or chat logs.
