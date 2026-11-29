-- 099_security_hardening.sql — closes the remaining cross-tenant and
-- audit-integrity gaps found by the security sweep.
--
-- This migration is additive and idempotent. It changes four things:
--
--   1. Public-schema grants. Supabase grants anon/authenticated a broad
--      default privilege set on public; project schemas were already
--      revoked, the platform tables were not. This revokes them
--      explicitly so enabling PostgREST can never expose clients, usage,
--      staff_sessions, report_objects or the ledgers.
--
--   2. usage CHECK constraints. Provider-reported token counts are
--      untrusted input; a negative value used to decrement the monthly
--      quota counter. The application clamps, the database now enforces.
--
--   3. admin_audit_log immutability. The table is append-only by
--      convention only. A trigger now blocks DELETE and any UPDATE that
--      rewrites history; the one legitimate update (status/duration
--      fill-in after the handler) still works. Only the postgres owner
--      may purge, which is the same credential already required for
--      migrations and backups.
--
--   4. auth_audit_log. Login failures lived only in Redis (15 min) and
--      stdout. After the lockout expired there was no way to answer
--      "who guessed passwords against this account". This adds a durable,
--      hashed-subject ledger. It stores no raw email address.

-- ---------------------------------------------------------------------
-- 1. Public schema grant hygiene
-- ---------------------------------------------------------------------

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
    EXECUTE 'REVOKE ALL ON ALL TABLES IN SCHEMA public FROM anon';
    EXECUTE 'REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM anon';
    EXECUTE 'ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE ALL ON TABLES FROM anon';
    EXECUTE 'ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE ALL ON SEQUENCES FROM anon';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
    EXECUTE 'REVOKE ALL ON ALL TABLES IN SCHEMA public FROM authenticated';
    EXECUTE 'REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM authenticated';
    EXECUTE 'ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE ALL ON TABLES FROM authenticated';
    EXECUTE 'ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE ALL ON SEQUENCES FROM authenticated';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'service_role') THEN
    -- service_role bypasses RLS and is server-only, but it must not read
    -- the platform registry through PostgREST either.
    EXECUTE 'REVOKE ALL ON ALL TABLES IN SCHEMA public FROM service_role';
    EXECUTE 'REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM service_role';
  END IF;
END $$;

-- app_runtime needs SELECT on clients (tenant registry) and INSERT on
-- usage through the definer; it must never own either table.
REVOKE DELETE, TRUNCATE, REFERENCES, TRIGGER ON public.clients FROM app_runtime;
REVOKE UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON public.usage FROM app_runtime;

-- Migration ledgers: deny by default even if a future grant appears.
DO $$
BEGIN
  IF to_regclass('public.project_migrations') IS NOT NULL THEN
    EXECUTE 'ALTER TABLE public.project_migrations ENABLE ROW LEVEL SECURITY';
    EXECUTE 'REVOKE ALL ON public.project_migrations FROM app_runtime';
  END IF;
  IF to_regclass('public.schema_migrations') IS NOT NULL THEN
    EXECUTE 'ALTER TABLE public.schema_migrations ENABLE ROW LEVEL SECURITY';
    EXECUTE 'REVOKE ALL ON public.schema_migrations FROM app_runtime';
  END IF;
END $$;

-- CORS suffix rules decide which browser origins may call the API. The
-- application validates every write, but a direct SQL insert must not be
-- able to add an over-broad rule either. NOT VALID: a legacy row that the
-- loader already skips must not abort the migration.
DO $$
BEGIN
  IF to_regclass('public.origin_suffix_rules') IS NOT NULL
     AND NOT EXISTS (
       SELECT 1 FROM pg_constraint
        WHERE conname = 'origin_suffix_shape'
          AND conrelid = 'public.origin_suffix_rules'::regclass
     ) THEN
    ALTER TABLE public.origin_suffix_rules
      ADD CONSTRAINT origin_suffix_shape
      CHECK (
        suffix ~ '^(\.[a-z0-9]([a-z0-9.-]*[a-z0-9])?|-[a-z0-9-]+(\.[a-z0-9-]+){2,})$'
      ) NOT VALID;
  END IF;
END $$;

-- ---------------------------------------------------------------------
-- 2. Non-negative usage ledger
-- ---------------------------------------------------------------------

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
     WHERE conname = 'usage_tokens_in_nonnegative'
       AND conrelid = 'public.usage'::regclass
  ) THEN
    ALTER TABLE public.usage
      ADD CONSTRAINT usage_tokens_in_nonnegative CHECK (tokens_in >= 0) NOT VALID;
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
     WHERE conname = 'usage_tokens_out_nonnegative'
       AND conrelid = 'public.usage'::regclass
  ) THEN
    ALTER TABLE public.usage
      ADD CONSTRAINT usage_tokens_out_nonnegative CHECK (tokens_out >= 0) NOT VALID;
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
     WHERE conname = 'usage_cost_nonnegative'
       AND conrelid = 'public.usage'::regclass
  ) THEN
    ALTER TABLE public.usage
      ADD CONSTRAINT usage_cost_nonnegative CHECK (cost_usd >= 0) NOT VALID;
  END IF;
END $$;

-- Validate only when legacy rows already satisfy the invariant. A single
-- provider-reported negative row from before the application clamp must
-- not block the deploy; the constraint still enforces every new write,
-- and the remaining NOT VALID state is visible in pg_constraint.
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM public.usage WHERE tokens_in < 0) THEN
    ALTER TABLE public.usage VALIDATE CONSTRAINT usage_tokens_in_nonnegative;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM public.usage WHERE tokens_out < 0) THEN
    ALTER TABLE public.usage VALIDATE CONSTRAINT usage_tokens_out_nonnegative;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM public.usage WHERE cost_usd < 0) THEN
    ALTER TABLE public.usage VALIDATE CONSTRAINT usage_cost_nonnegative;
  END IF;
END $$;

-- ---------------------------------------------------------------------
-- 3. Append-only admin audit
-- ---------------------------------------------------------------------

CREATE OR REPLACE FUNCTION public.admin_audit_log_guard()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    IF current_user = 'postgres' THEN
      -- Retention/refresh by the owner. The admin DSN is already the
      -- highest-trust credential (migrations, backups); no other role
      -- may erase history.
      RETURN OLD;
    END IF;
    RAISE EXCEPTION 'admin_audit_log is append-only';
  END IF;

  -- The middleware fills in status/duration after the handler. Nothing
  -- else about an existing row may change.
  IF NEW.id          IS DISTINCT FROM OLD.id
     OR NEW.occurred_at IS DISTINCT FROM OLD.occurred_at
     OR NEW.actor       IS DISTINCT FROM OLD.actor
     OR NEW.action      IS DISTINCT FROM OLD.action
     OR NEW.target      IS DISTINCT FROM OLD.target
     OR NEW.method      IS DISTINCT FROM OLD.method
     OR NEW.path        IS DISTINCT FROM OLD.path
     OR NEW.request_id  IS DISTINCT FROM OLD.request_id
     OR NEW.remote_addr IS DISTINCT FROM OLD.remote_addr
     OR NEW.detail      IS DISTINCT FROM OLD.detail THEN
    RAISE EXCEPTION 'admin_audit_log history is immutable';
  END IF;
  RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS admin_audit_log_guard ON public.admin_audit_log;
CREATE TRIGGER admin_audit_log_guard
  BEFORE UPDATE OR DELETE ON public.admin_audit_log
  FOR EACH ROW EXECUTE FUNCTION public.admin_audit_log_guard();

REVOKE ALL ON public.admin_audit_log FROM PUBLIC;
DO $$
DECLARE
  r text;
BEGIN
  FOREACH r IN ARRAY ARRAY[
    'app_runtime', 'anon', 'authenticated', 'service_role',
    'backup_reader', 'delivery_caller', 'auth_definer',
    'report_definer', 'quota_reader', 'delivery_worker'
  ] LOOP
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('REVOKE ALL ON public.admin_audit_log FROM %I', r);
      IF to_regclass('public.admin_audit_log_id_seq') IS NOT NULL THEN
        EXECUTE format('REVOKE ALL ON SEQUENCE public.admin_audit_log_id_seq FROM %I', r);
      END IF;
    END IF;
  END LOOP;
END $$;

-- ---------------------------------------------------------------------
-- 4. Durable login audit
-- ---------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS public.auth_audit_log (
  id           bigserial PRIMARY KEY,
  occurred_at  timestamptz NOT NULL DEFAULT now(),
  tenant_id    text NOT NULL DEFAULT '',
  subject_hash text NOT NULL DEFAULT '',
  event        text NOT NULL,
  result       text NOT NULL,
  remote_addr  text NOT NULL DEFAULT '',
  request_id   text NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS auth_audit_log_occurred_idx
  ON public.auth_audit_log (occurred_at DESC);
CREATE INDEX IF NOT EXISTS auth_audit_log_subject_idx
  ON public.auth_audit_log (subject_hash, occurred_at DESC);

ALTER TABLE public.auth_audit_log ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON public.auth_audit_log FROM PUBLIC;

-- The runtime pool performs logins, so it must be able to append an
-- outcome. INSERT only, with a permissive write policy; no SELECT grant,
-- so app_runtime can neither read other attempts nor learn the ledger.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_runtime') THEN
    GRANT INSERT ON public.auth_audit_log TO app_runtime;
    IF to_regclass('public.auth_audit_log_id_seq') IS NOT NULL THEN
      GRANT USAGE, SELECT ON SEQUENCE public.auth_audit_log_id_seq TO app_runtime;
    END IF;
  END IF;
END $$;
DROP POLICY IF EXISTS auth_audit_write_runtime ON public.auth_audit_log;
CREATE POLICY auth_audit_write_runtime ON public.auth_audit_log
  FOR INSERT
  TO app_runtime
  WITH CHECK (true);
DO $$
DECLARE
  r text;
BEGIN
  FOREACH r IN ARRAY ARRAY[
    'app_runtime', 'anon', 'authenticated', 'service_role',
    'backup_reader', 'delivery_caller', 'auth_definer',
    'report_definer', 'quota_reader', 'delivery_worker'
  ] LOOP
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('REVOKE ALL ON public.auth_audit_log FROM %I', r);
      IF to_regclass('public.auth_audit_log_id_seq') IS NOT NULL THEN
        EXECUTE format('REVOKE ALL ON SEQUENCE public.auth_audit_log_id_seq FROM %I', r);
      END IF;
    END IF;
  END LOOP;
END $$;

-- Retention: the login ledger keeps hashed subjects, never raw emails.
CREATE OR REPLACE FUNCTION private.purge_auth_audit(p_before timestamptz)
RETURNS bigint
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  n bigint;
BEGIN
  DELETE FROM public.auth_audit_log WHERE occurred_at < p_before;
  GET DIAGNOSTICS n = ROW_COUNT;
  RETURN n;
END
$function$;

REVOKE ALL ON FUNCTION private.purge_auth_audit(timestamptz) FROM PUBLIC;

COMMENT ON TABLE public.auth_audit_log IS
  'Durable login audit. subject_hash = sha256(tenant \x00 email); no raw address is stored.';
