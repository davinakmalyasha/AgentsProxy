# Security-sensitive API contracts

## Mutating agent-tool approvals

When an ADK `Mutating` tool is called without `approval_id`, the tool does not
execute. It returns:

```json
{
  "result": "approval_required",
  "approval_id": "uuid",
  "expires_in": 300,
  "message": "A human must approve this action. Retry the same call with approval_id after approval."
}
```

An authenticated tenant owner reviews the exact arguments and decides:

```http
GET /v1/agent/approvals
X-Session-Token: <staff session>
```

```http
POST /v1/agent/approvals/{id}
X-Session-Token: <owner session>
Content-Type: application/json

{"decision":"approved"}
```

`decision` is `approved` or `denied`. List/decide execute through the
`platform_admin` pool; the tenant SQL credential cannot approve its own work.
There is at most one pending/approved capability per tenant, user, session,
tool, and exact argument hash. The model retries the original tool with the
same business arguments plus `approval_id`; the runtime strips that capability
before calling native or external MCP tools. Approved capabilities expire
after five minutes and are single-use.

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
per-tool annotations, not the HTTP POST verb; WhatsApp/email tools require both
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
