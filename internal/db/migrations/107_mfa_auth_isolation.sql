-- 107_mfa_auth_isolation.sql — isolate staff MFA behind auth_runtime.
--
-- app_runtime executes tenant/business SQL and must never be able to enumerate,
-- replace, disable, or consume another tenant's MFA state. The authentication
-- service connects through auth_runtime; project providers continue to use the
-- app_runtime pool. MFA definers remain owned by mfa_owner so login can run
-- before a tenant GUC exists, but only auth_runtime may execute them.
--
-- MFA ciphertext is exactly AES-GCM(nonce[12] || secret[20] || tag[16]) = 48
-- bytes. The application binds the tenant and user as AAD. Invalid legacy
-- enabled rows receive an unreadable 48-byte poison value so MFA remains
-- enabled and fails closed until an operator repairs/re-enrolls the account;
-- corruption must never silently downgrade an account to password-only.

-- Provision the login password out of band (never in a migration):
--   ALTER ROLE auth_runtime PASSWORD '<random>';
-- AUTH_DATABASE_URL must authenticate as this exact role.

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'auth_runtime') THEN
    CREATE ROLE auth_runtime LOGIN;
  END IF;
  ALTER ROLE auth_runtime LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEROLE NOCREATEDB NOREPLICATION;
END $$;

-- Let the migration/test administrator assume the role for privilege probes,
-- matching the existing auth_definer/platform role convention.
GRANT auth_runtime TO postgres;
GRANT USAGE ON SCHEMA public, private TO auth_runtime;

-- Session primitives used by the auth service. Project profile reads stay on
-- the app_runtime provider pool; these definers expose only session routing.
GRANT EXECUTE ON FUNCTION
  private.staff_session_create(text, uuid, text, timestamptz),
  private.staff_session_resolve_v2(text),
  private.delete_session(text)
TO auth_runtime;

-- Durable auth audit is append-only for this role as well. Keep the existing
-- app_runtime insert grant during the rolling compatibility window.
GRANT INSERT ON public.auth_audit_log TO auth_runtime;
GRANT USAGE, SELECT ON SEQUENCE public.auth_audit_log_id_seq TO auth_runtime;
DROP POLICY IF EXISTS auth_audit_write_auth ON public.auth_audit_log;
CREATE POLICY auth_audit_write_auth ON public.auth_audit_log
  FOR INSERT TO auth_runtime WITH CHECK (true);

-- Recent-auth checks use the original password/MFA authentication timestamp,
-- not last_seen_at (which is touched by ordinary requests and is not step-up).
CREATE OR REPLACE FUNCTION private.staff_session_recent(
  p_token_hash text, p_max_age interval)
RETURNS boolean
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $function$
  SELECT COALESCE(
           p_max_age > interval '0'
           AND p_max_age <= interval '1 day'
           AND EXISTS (
             SELECT 1
               FROM public.staff_sessions s
              WHERE s.token_hash = p_token_hash
                AND s.expires_at > pg_catalog.now()
                AND s.created_at >= pg_catalog.now() - p_max_age
           ),
           false
         );
$function$;

ALTER FUNCTION private.staff_session_recent(text, interval) OWNER TO auth_definer;
REVOKE ALL ON FUNCTION private.staff_session_recent(text, interval) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION private.staff_session_recent(text, interval) TO auth_runtime;

-- Repair the confirmed empty/short-ciphertext state before installing checks.
-- Keep enabled_at set, but replace the unusable secret with a shape-valid
-- ciphertext that cannot pass GCM authentication. Clear recovery hashes so
-- they cannot bypass the failed decryption. The account remains fail-closed.
UPDATE public.staff_mfa
   SET secret_ciphertext = pg_catalog.decode(pg_catalog.repeat('00', 48), 'hex'),
       recovery_hashes = '[]'::jsonb,
       updated_at = pg_catalog.now()
 WHERE enabled_at IS NOT NULL
   AND (secret_ciphertext IS NULL OR octet_length(secret_ciphertext) <> 48);

UPDATE public.staff_mfa
   SET secret_ciphertext = NULL,
       updated_at = pg_catalog.now()
 WHERE secret_ciphertext IS NOT NULL
   AND octet_length(secret_ciphertext) <> 48;

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
     WHERE conname = 'staff_mfa_ciphertext_shape'
       AND conrelid = 'public.staff_mfa'::regclass
  ) THEN
    ALTER TABLE public.staff_mfa
      ADD CONSTRAINT staff_mfa_ciphertext_shape
      CHECK (secret_ciphertext IS NULL OR octet_length(secret_ciphertext) = 48);
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
     WHERE conname = 'staff_mfa_enabled_has_secret'
       AND conrelid = 'public.staff_mfa'::regclass
  ) THEN
    ALTER TABLE public.staff_mfa
      ADD CONSTRAINT staff_mfa_enabled_has_secret
      CHECK (enabled_at IS NULL
             OR (secret_ciphertext IS NOT NULL AND octet_length(secret_ciphertext) = 48));
  END IF;
END $$;

CREATE OR REPLACE FUNCTION private.staff_mfa_upsert(
  p_tenant text, p_user text, p_secret bytea,
  p_recovery jsonb, p_enable boolean, p_step bigint DEFAULT NULL)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
BEGIN
  IF p_secret IS NULL OR octet_length(p_secret) <> 48 THEN
    RAISE EXCEPTION 'MFA ciphertext must be exactly 48 bytes';
  END IF;
  IF p_enable AND (p_step IS NULL OR p_step <= 0) THEN
    RAISE EXCEPTION 'enabled MFA requires a positive last-used step';
  END IF;

  INSERT INTO public.staff_mfa
         (tenant_id, user_id, secret_ciphertext, recovery_hashes,
          enabled_at, last_used_step, updated_at)
  VALUES (p_tenant, p_user, p_secret, p_recovery,
          CASE WHEN p_enable THEN pg_catalog.now() ELSE NULL END,
          p_step, pg_catalog.now())
  ON CONFLICT (tenant_id, user_id) DO UPDATE
     SET secret_ciphertext = EXCLUDED.secret_ciphertext,
         recovery_hashes = EXCLUDED.recovery_hashes,
         enabled_at = CASE WHEN p_enable THEN pg_catalog.now() ELSE NULL END,
         last_used_step = EXCLUDED.last_used_step,
         updated_at = pg_catalog.now();
END;
$function$;

-- Enrollment bootstrap uses opaque, hashed, short-lived, single-use DB
-- capabilities. "enroll" is consumed when the secret is issued; the response
-- carries a fresh "verify" capability, consumed on its first use so a leaked
-- token cannot be used for an online TOTP guessing loop.
CREATE TABLE IF NOT EXISTS public.staff_mfa_enrollment_capabilities (
  token_hash  text PRIMARY KEY,
  tenant_id   text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  user_id     text NOT NULL,
  purpose     text NOT NULL CHECK (purpose IN ('enroll', 'verify')),
  expires_at  timestamptz NOT NULL,
  consumed_at timestamptz,
  created_at  timestamptz NOT NULL DEFAULT pg_catalog.now()
);

CREATE INDEX IF NOT EXISTS staff_mfa_enrollment_active_idx
  ON public.staff_mfa_enrollment_capabilities (tenant_id, user_id, purpose)
  WHERE consumed_at IS NULL;

ALTER TABLE public.staff_mfa_enrollment_capabilities ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.staff_mfa_enrollment_capabilities FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS staff_mfa_enrollment_isolation
  ON public.staff_mfa_enrollment_capabilities;
CREATE POLICY staff_mfa_enrollment_isolation
  ON public.staff_mfa_enrollment_capabilities
  FOR ALL USING (tenant_id = current_setting('app.tenant_id', true))
  WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

REVOKE ALL ON public.staff_mfa_enrollment_capabilities FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE
  ON public.staff_mfa_enrollment_capabilities TO mfa_owner;

CREATE OR REPLACE FUNCTION private.staff_mfa_enrollment_create(
  p_tenant text, p_user text, p_hash text, p_purpose text, p_ttl interval)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
BEGIN
  IF octet_length(p_hash) <> 64 OR p_hash !~ '^[0-9a-f]{64}$' THEN
    RAISE EXCEPTION 'invalid MFA enrollment capability hash';
  END IF;
  IF p_purpose NOT IN ('enroll', 'verify') THEN
    RAISE EXCEPTION 'invalid MFA enrollment capability purpose';
  END IF;
  IF p_ttl <= interval '0' OR p_ttl > interval '1 hour' THEN
    RAISE EXCEPTION 'MFA enrollment capability ttl must be between 0 and 1 hour';
  END IF;

  DELETE FROM public.staff_mfa_enrollment_capabilities c
   WHERE c.tenant_id = p_tenant AND c.user_id = p_user
     AND c.purpose = p_purpose AND c.consumed_at IS NULL;

  INSERT INTO public.staff_mfa_enrollment_capabilities
         (token_hash, tenant_id, user_id, purpose, expires_at)
  VALUES (p_hash, p_tenant, p_user, p_purpose, pg_catalog.now() + p_ttl);
END;
$function$;

CREATE OR REPLACE FUNCTION private.staff_mfa_enrollment_get(
  p_hash text, p_purpose text)
RETURNS TABLE(tenant_id text, user_id text)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $function$
  SELECT c.tenant_id, c.user_id
    FROM public.staff_mfa_enrollment_capabilities c
   WHERE c.token_hash = p_hash
     AND c.purpose = p_purpose
     AND c.consumed_at IS NULL
     AND c.expires_at > pg_catalog.now();
$function$;

CREATE OR REPLACE FUNCTION private.staff_mfa_enrollment_consume(
  p_hash text, p_purpose text)
RETURNS TABLE(tenant_id text, user_id text)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
BEGIN
  RETURN QUERY
    UPDATE public.staff_mfa_enrollment_capabilities c
       SET consumed_at = pg_catalog.now()
     WHERE c.token_hash = p_hash
       AND c.purpose = p_purpose
       AND c.consumed_at IS NULL
       AND c.expires_at > pg_catalog.now()
    RETURNING c.tenant_id, c.user_id;
END;
$function$;

ALTER FUNCTION private.staff_mfa_upsert(text, text, bytea, jsonb, boolean, bigint)
  OWNER TO mfa_owner;
ALTER FUNCTION private.staff_mfa_enrollment_create(text, text, text, text, interval)
  OWNER TO mfa_owner;
ALTER FUNCTION private.staff_mfa_enrollment_get(text, text)
  OWNER TO mfa_owner;
ALTER FUNCTION private.staff_mfa_enrollment_consume(text, text)
  OWNER TO mfa_owner;

REVOKE ALL ON FUNCTION
  private.staff_mfa_get(text, text),
  private.staff_mfa_upsert(text, text, bytea, jsonb, boolean, bigint),
  private.staff_mfa_consume_step(text, text, bigint),
  private.staff_mfa_consume_recovery(text, text, text),
  private.staff_mfa_disable(text, text),
  private.staff_mfa_enrollment_create(text, text, text, text, interval),
  private.staff_mfa_enrollment_get(text, text),
  private.staff_mfa_enrollment_consume(text, text)
FROM PUBLIC;

REVOKE ALL ON FUNCTION
  private.staff_mfa_get(text, text),
  private.staff_mfa_upsert(text, text, bytea, jsonb, boolean, bigint),
  private.staff_mfa_consume_step(text, text, bigint),
  private.staff_mfa_consume_recovery(text, text, text),
  private.staff_mfa_disable(text, text),
  private.staff_mfa_enrollment_create(text, text, text, text, interval),
  private.staff_mfa_enrollment_get(text, text),
  private.staff_mfa_enrollment_consume(text, text)
FROM app_runtime;

GRANT EXECUTE ON FUNCTION
  private.staff_mfa_get(text, text),
  private.staff_mfa_upsert(text, text, bytea, jsonb, boolean, bigint),
  private.staff_mfa_consume_step(text, text, bigint),
  private.staff_mfa_consume_recovery(text, text, text),
  private.staff_mfa_disable(text, text),
  private.staff_mfa_enrollment_create(text, text, text, text, interval),
  private.staff_mfa_enrollment_get(text, text),
  private.staff_mfa_enrollment_consume(text, text)
TO auth_runtime;

REVOKE ALL ON public.staff_mfa FROM app_runtime;
REVOKE ALL ON public.staff_mfa_enrollment_capabilities FROM app_runtime;

-- Enabling or disabling a second factor invalidates every existing session
-- for that user. A password-only session created before enrollment must not
-- survive the security change.
CREATE OR REPLACE FUNCTION private.staff_session_revoke_user(
  p_tenant text, p_user text)
RETURNS bigint
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n bigint;
BEGIN
  DELETE FROM public.staff_sessions s
   WHERE s.tenant_id = p_tenant AND s.user_id = p_user::uuid;
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n;
END;
$function$;
ALTER FUNCTION private.staff_session_revoke_user(text, text) OWNER TO auth_definer;
REVOKE ALL ON FUNCTION private.staff_session_revoke_user(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION private.staff_session_revoke_user(text, text) TO auth_runtime;

COMMENT ON TABLE public.staff_mfa IS
  'Tenant staff TOTP enrollment. AES-GCM ciphertext is 48 bytes and AAD-bound to tenant/user; auth_runtime definers only.';
COMMENT ON TABLE public.staff_mfa_enrollment_capabilities IS
  'Hashed, short-lived, single-use MFA enrollment/verification capabilities; auth_runtime definers only.';
