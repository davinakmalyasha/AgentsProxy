-- 105_staff_mfa.sql — TOTP MFA for tenant staff accounts.
--
-- Secrets are AES-GCM ciphertext produced by the application with
-- MFA_ENCRYPTION_KEY; Postgres never receives the key. Recovery codes are
-- stored only as SHA-256 hashes. The runtime reaches the table through
-- mfa_owner definers because login happens before a tenant GUC exists.

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mfa_owner') THEN
    CREATE ROLE mfa_owner NOLOGIN;
  END IF;
  ALTER ROLE mfa_owner NOLOGIN NOSUPERUSER BYPASSRLS NOCREATEROLE NOCREATEDB NOREPLICATION;
END $$;

GRANT mfa_owner TO postgres;
GRANT USAGE ON SCHEMA public, private TO mfa_owner;
GRANT USAGE, CREATE ON SCHEMA private TO mfa_owner;

CREATE TABLE IF NOT EXISTS public.staff_mfa (
  tenant_id        text NOT NULL REFERENCES clients(tenant_id) ON DELETE CASCADE,
  user_id          text NOT NULL,
  secret_ciphertext bytea,
  recovery_hashes  jsonb NOT NULL DEFAULT '[]'::jsonb,
  enabled_at       timestamptz,
  last_used_step   bigint,
  created_at       timestamptz NOT NULL DEFAULT now(),
  updated_at       timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, user_id)
);

ALTER TABLE public.staff_mfa ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.staff_mfa FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS staff_mfa_isolation ON public.staff_mfa;
CREATE POLICY staff_mfa_isolation ON public.staff_mfa
  FOR ALL USING (tenant_id = current_setting('app.tenant_id', true))
  WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

REVOKE ALL ON public.staff_mfa FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.staff_mfa TO mfa_owner;

CREATE OR REPLACE FUNCTION private.staff_mfa_get(p_tenant text, p_user text)
RETURNS TABLE(secret_ciphertext bytea, recovery_hashes jsonb,
              enabled_at timestamptz, last_used_step bigint)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $function$
  SELECT m.secret_ciphertext, m.recovery_hashes, m.enabled_at, m.last_used_step
    FROM public.staff_mfa m
   WHERE m.tenant_id = p_tenant AND m.user_id = p_user;
$function$;

CREATE OR REPLACE FUNCTION private.staff_mfa_upsert(
  p_tenant text, p_user text, p_secret bytea,
  p_recovery jsonb, p_enable boolean, p_step bigint DEFAULT NULL)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
BEGIN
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

CREATE OR REPLACE FUNCTION private.staff_mfa_consume_step(
  p_tenant text, p_user text, p_step bigint)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n integer;
BEGIN
  UPDATE public.staff_mfa m
     SET last_used_step = p_step, updated_at = pg_catalog.now()
   WHERE m.tenant_id = p_tenant
     AND m.user_id = p_user
     AND m.enabled_at IS NOT NULL
     AND (m.last_used_step IS NULL OR m.last_used_step < p_step);
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n > 0;
END;
$function$;

CREATE OR REPLACE FUNCTION private.staff_mfa_consume_recovery(
  p_tenant text, p_user text, p_hash text)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n integer;
BEGIN
  UPDATE public.staff_mfa m
     SET recovery_hashes = COALESCE((
           SELECT pg_catalog.jsonb_agg(h)
             FROM pg_catalog.jsonb_array_elements_text(m.recovery_hashes) h
            WHERE h <> p_hash
         ), '[]'::jsonb),
         updated_at = pg_catalog.now()
   WHERE m.tenant_id = p_tenant
     AND m.user_id = p_user
     AND m.enabled_at IS NOT NULL
     AND m.recovery_hashes @> pg_catalog.to_jsonb(p_hash);
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n > 0;
END;
$function$;

CREATE OR REPLACE FUNCTION private.staff_mfa_disable(p_tenant text, p_user text)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n integer;
BEGIN
  DELETE FROM public.staff_mfa m
   WHERE m.tenant_id = p_tenant AND m.user_id = p_user;
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n > 0;
END;
$function$;

ALTER FUNCTION private.staff_mfa_get(text, text) OWNER TO mfa_owner;
ALTER FUNCTION private.staff_mfa_upsert(text, text, bytea, jsonb, boolean, bigint) OWNER TO mfa_owner;
ALTER FUNCTION private.staff_mfa_consume_step(text, text, bigint) OWNER TO mfa_owner;
ALTER FUNCTION private.staff_mfa_consume_recovery(text, text, text) OWNER TO mfa_owner;
ALTER FUNCTION private.staff_mfa_disable(text, text) OWNER TO mfa_owner;

REVOKE ALL ON FUNCTION private.staff_mfa_get(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.staff_mfa_upsert(text, text, bytea, jsonb, boolean, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.staff_mfa_consume_step(text, text, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.staff_mfa_consume_recovery(text, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.staff_mfa_disable(text, text) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION
  private.staff_mfa_get(text, text),
  private.staff_mfa_upsert(text, text, bytea, jsonb, boolean, bigint),
  private.staff_mfa_consume_step(text, text, bigint),
  private.staff_mfa_consume_recovery(text, text, text),
  private.staff_mfa_disable(text, text)
TO app_runtime;

COMMENT ON TABLE public.staff_mfa IS
  'Tenant staff TOTP enrollment. Secrets are application-encrypted; recovery codes are hashed.';
