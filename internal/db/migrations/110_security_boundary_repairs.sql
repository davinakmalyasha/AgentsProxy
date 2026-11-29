-- 110_security_boundary_repairs.sql — report capability lifetime repairs.
--
-- Report-job expiry is an absolute capability boundary. Migration 101's
-- completion RPC reset expires_at to now() + 7 days, so every successful build
-- silently renewed the public link. Its claim RPC also ignored expires_at,
-- allowing an expired pending job to be rebuilt forever.
--
-- This migration is additive: defaults/constraints plus same-signature
-- function replacements. It preserves report_worker ownership and the exact
-- platform_admin EXECUTE grants from 101; no new role or table grant is added.

ALTER TABLE public.report_jobs
  ALTER COLUMN expires_at SET DEFAULT pg_catalog.now() + interval '7 days';

-- Existing rows were normally enqueued with created_at + 7 days. Clamp rows
-- that completion extended, and give legacy NULL rows the same bounded life.
UPDATE public.report_jobs
   SET expires_at = created_at + interval '7 days'
 WHERE expires_at IS NULL
    OR expires_at > created_at + interval '7 days';

ALTER TABLE public.report_jobs
  ALTER COLUMN expires_at SET NOT NULL;

COMMENT ON COLUMN public.report_jobs.expires_at IS
  'Absolute public-link expiry. Claim and completion never extend it.';

-- Intake idempotency is user-scoped in the application. Replace the old
-- global UNIQUE constraint so one user reusing another user's key creates a
-- new order instead of failing with a unique violation.
ALTER TABLE public.orders DROP CONSTRAINT IF EXISTS orders_idempotency_key_key;
CREATE UNIQUE INDEX IF NOT EXISTS orders_idempotency_user_key
  ON public.orders (user_id, idempotency_key)
  WHERE idempotency_key IS NOT NULL;

CREATE OR REPLACE FUNCTION private.report_job_claim()
RETURNS TABLE(id uuid, tenant_id text, from_date date, to_date date,
              kind text, attempts integer)
LANGUAGE sql
VOLATILE
SECURITY DEFINER
SET search_path = ''
AS $function$
  WITH due AS (
    SELECT j.id
      FROM public.report_jobs j
     WHERE j.status = 'pending'
       AND j.expires_at > pg_catalog.now()
     ORDER BY j.created_at
     LIMIT 1
     FOR UPDATE SKIP LOCKED
  ), claimed AS (
    UPDATE public.report_jobs j
       SET status = 'working',
           claimed_at = pg_catalog.now(),
           attempts = j.attempts + 1,
           updated_at = pg_catalog.now()
      FROM due
     WHERE j.id = due.id
       AND j.expires_at > pg_catalog.now()
     RETURNING j.id, j.tenant_id, j.from_date, j.to_date, j.kind, j.attempts
  )
  SELECT c.id, c.tenant_id, c.from_date, c.to_date, c.kind, c.attempts
    FROM claimed c;
$function$;

CREATE OR REPLACE FUNCTION private.report_job_complete(
  p_id uuid, p_object_key text, p_filename text, p_size integer)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n integer;
BEGIN
  UPDATE public.report_jobs j
     SET status = 'done',
         claimed_at = NULL,
         object_key = p_object_key,
         filename = p_filename,
         size_bytes = GREATEST(p_size, 0),
         error = '',
         updated_at = pg_catalog.now()
   WHERE j.id = p_id
     AND j.status = 'working'
     AND j.expires_at > pg_catalog.now();
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n > 0;
END;
$function$;

ALTER FUNCTION private.report_job_claim() OWNER TO report_worker;
ALTER FUNCTION private.report_job_complete(uuid, text, text, integer) OWNER TO report_worker;

REVOKE ALL ON FUNCTION private.report_job_claim() FROM PUBLIC;
REVOKE ALL ON FUNCTION private.report_job_complete(uuid, text, text, integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION
  private.report_job_claim(),
  private.report_job_complete(uuid, text, text, integer)
TO platform_admin;

-- Extend the Go janitor without replacing the migration-101 function body.
-- ops/retention.sql remains the authoritative Supabase scheduler.
CREATE OR REPLACE FUNCTION private.maintenance_tick_v2()
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
BEGIN
  PERFORM private.maintenance_tick();

  DELETE FROM public.staff_mfa_enrollment_capabilities
   WHERE expires_at < pg_catalog.now() - interval '1 day'
      OR (consumed_at IS NOT NULL
          AND consumed_at < pg_catalog.now() - interval '90 days');

  DELETE FROM public.quota_reservations
   WHERE billing_month < (pg_catalog.now() - interval '400 days')::date;
END;
$function$;

ALTER FUNCTION private.maintenance_tick_v2() OWNER TO maintenance_owner;
REVOKE ALL ON FUNCTION private.maintenance_tick_v2() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION private.maintenance_tick_v2() TO platform_admin;
