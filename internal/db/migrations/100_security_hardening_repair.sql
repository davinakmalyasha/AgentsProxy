-- 100_security_hardening_repair.sql — repairs and follow-up schema for the
-- 099 hardening pass. Kept as a new migration so an environment that has
-- already applied 099 does not hit the migration checksum guard.
--
-- Repairs:
--   1. 099 granted app_runtime INSERT on auth_audit_log and then revoked it
--      in the same transaction. Re-apply the grant and sequence privilege.
--   2. Agent-only accounts must not have a usable/derivable password. New
--      Google JIT rows set password_login_enabled=false; existing linked
--      rows are disabled and can continue through Google SSO.
--   3. Signup and post-password OTP challenges are opaque capabilities.
--   4. Report-job links get an absolute expiry.
--   5. auth_definer is narrowed to the columns its resolver needs.
--   6. Legacy negative usage rows are clamped and constraints validated.
--   7. Public-schema roles lose default EXECUTE/table privileges for future
--      objects too.

-- 1. Durable login audit: undo the accidental 099 revoke.
DO $$
BEGIN
  IF to_regclass('public.auth_audit_log') IS NOT NULL THEN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_runtime') THEN
      GRANT INSERT ON public.auth_audit_log TO app_runtime;
      IF to_regclass('public.auth_audit_log_id_seq') IS NOT NULL THEN
        GRANT USAGE, SELECT ON SEQUENCE public.auth_audit_log_id_seq TO app_runtime;
      END IF;
    END IF;
  END IF;
END $$;

-- 2. Password-login policy for Google-only accounts.
ALTER TABLE public.users
  ADD COLUMN IF NOT EXISTS password_login_enabled boolean NOT NULL DEFAULT true;
UPDATE public.users
   SET password_login_enabled = false
 WHERE google_sub IS NOT NULL;
-- Also invalidate the old derivable placeholder hash immediately, so an
-- instance still running the previous binary during a rolling deploy cannot
-- authenticate with "unusable-<username>" before it is replaced.
UPDATE public.users
   SET password_hash = crypt(encode(gen_random_bytes(32), 'hex'), gen_salt('bf'))
 WHERE google_sub IS NOT NULL;

-- 3. Opaque signup and OTP challenge capabilities.
ALTER TABLE public.signup_requests
  ADD COLUMN IF NOT EXISTS secret_hash text NOT NULL DEFAULT '';
ALTER TABLE public.login_otps
  ADD COLUMN IF NOT EXISTS challenge_hash text NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS signup_requests_secret_idx
  ON public.signup_requests (secret_hash);
CREATE INDEX IF NOT EXISTS login_otps_challenge_idx
  ON public.login_otps (challenge_hash);

-- 4. Report-job capability expiry. Existing rows get a bounded lifetime;
--    the handler also refuses to mint after this timestamp.
ALTER TABLE public.report_jobs
  ADD COLUMN IF NOT EXISTS expires_at timestamptz;
UPDATE public.report_jobs
   SET expires_at = COALESCE(expires_at, created_at + interval '7 days')
 WHERE expires_at IS NULL;
CREATE INDEX IF NOT EXISTS report_jobs_expires_idx
  ON public.report_jobs (expires_at);

-- The capability lookup now carries the expiry so the HTTP handler can
-- refuse to re-mint a ticket after the job's usable life. The return type
-- changed, so drop before recreating.
DROP FUNCTION IF EXISTS private.report_job_get(uuid);
CREATE OR REPLACE FUNCTION private.report_job_get(p_id uuid)
RETURNS TABLE(tenant_id text, status text, object_key text, filename text,
              size_bytes integer, error text, expires_at timestamptz)
LANGUAGE sql
SECURITY DEFINER
SET search_path = ''
AS $$
  SELECT j.tenant_id, j.status, j.object_key, j.filename, j.size_bytes, j.error, j.expires_at
    FROM public.report_jobs j
   WHERE j.id = p_id;
$$;
ALTER FUNCTION private.report_job_get(uuid) OWNER TO postgres;
REVOKE ALL ON FUNCTION private.report_job_get(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION private.report_job_get(uuid) TO app_runtime;

-- 5. auth_definer needs routing columns, not token_hash/quota/PII.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'auth_definer') THEN
    REVOKE SELECT ON public.clients FROM auth_definer;
    GRANT SELECT (id, tenant_id, db_schema, status, vertical, features)
      ON public.clients TO auth_definer;
  END IF;
END $$;

-- 6. Legacy provider-reported negative usage must not become a quota credit.
UPDATE public.usage
   SET tokens_in = GREATEST(tokens_in, 0),
       tokens_out = GREATEST(tokens_out, 0),
       cost_usd = GREATEST(cost_usd, 0)
 WHERE tokens_in < 0 OR tokens_out < 0 OR cost_usd < 0;
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_constraint
              WHERE conname = 'usage_tokens_in_nonnegative'
                AND conrelid = 'public.usage'::regclass) THEN
    ALTER TABLE public.usage VALIDATE CONSTRAINT usage_tokens_in_nonnegative;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_constraint
              WHERE conname = 'usage_tokens_out_nonnegative'
                AND conrelid = 'public.usage'::regclass) THEN
    ALTER TABLE public.usage VALIDATE CONSTRAINT usage_tokens_out_nonnegative;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_constraint
              WHERE conname = 'usage_cost_nonnegative'
                AND conrelid = 'public.usage'::regclass) THEN
    ALTER TABLE public.usage VALIDATE CONSTRAINT usage_cost_nonnegative;
  END IF;
END $$;

-- 7. Harden future public-schema objects, not only current ones.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'service_role') THEN
    EXECUTE 'ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE ALL ON TABLES FROM service_role';
    EXECUTE 'ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE ALL ON SEQUENCES FROM service_role';
    EXECUTE 'ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE ALL ON FUNCTIONS FROM service_role';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
    EXECUTE 'REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA public FROM anon';
    EXECUTE 'ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE EXECUTE ON FUNCTIONS FROM anon';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
    EXECUTE 'REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA public FROM authenticated';
    EXECUTE 'ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE EXECUTE ON FUNCTIONS FROM authenticated';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'service_role') THEN
    EXECUTE 'REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA public FROM service_role';
  END IF;
END $$;

-- 8. Keep the login-ledger result vocabulary bounded.
DO $$
BEGIN
  IF to_regclass('public.auth_audit_log') IS NOT NULL
     AND NOT EXISTS (
       SELECT 1 FROM pg_constraint
        WHERE conname = 'auth_audit_result_shape'
          AND conrelid = 'public.auth_audit_log'::regclass
     ) THEN
    ALTER TABLE public.auth_audit_log
      ADD CONSTRAINT auth_audit_result_shape
      CHECK (result IN ('success', 'invalid', 'locked', 'rate_limited', 'inactive'))
      NOT VALID;
  END IF;
END $$;
