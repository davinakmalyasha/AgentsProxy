-- 101_least_privilege_roles.sql — remove the superuser from the runtime.
--
-- Before this migration cmd/server opened DATABASE_ADMIN_URL (postgres or
-- another BYPASSRLS role) for four different jobs:
--
--   * /v1/admin provisioning + audit
--   * the DFD agency plane
--   * the report-job worker (cross-tenant claim)
--   * reminder/notification/retention background loops
--
-- That made every SQL injection or handler bug in those surfaces a
-- database-wide compromise. This migration creates the narrow roles the
-- binary now uses instead:
--
--   platform_admin   LOGIN NOBYPASSRLS  admin REST, tenant health, report
--                                      worker RPCs, maintenance RPC
--   agency_runtime   LOGIN NOBYPASSRLS  /api/v1, /api/agent and /mcp only
--   schema_reader    LOGIN NOBYPASSRLS  read-only migration/drift checks
--   report_worker    NOLOGIN BYPASSRLS  owns report_jobs claim/complete/fail
--   maintenance_owner NOLOGIN BYPASSRLS owns the retention purge
--   registry_reader  NOLOGIN BYPASSRLS  owns the clients lookup definers
--
-- Passwords are never stored in a migration. Provision them out of band:
--   ALTER ROLE platform_admin PASSWORD '<random>';
--   ALTER ROLE agency_runtime PASSWORD '<random>';
-- and point PLATFORM_DATABASE_URL / AGENCY_DATABASE_URL at those roles.
--
-- Additive-only: roles, grants, policies, and functions. No table data is
-- rewritten and no existing role loses a privilege here (102 does the
-- clients revocation once the binary stops querying it directly).

-- ---------------------------------------------------------------------------
-- 1. Roles.
-- ---------------------------------------------------------------------------

DO $$
BEGIN
  -- Create with final attributes. Supabase's postgres is CREATEROLE but not
  -- SUPERUSER; it can CREATE ROLE with these attributes but cannot ALTER a
  -- role's SUPERUSER/BYPASSRLS/replication attributes afterward.
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'platform_admin') THEN
    CREATE ROLE platform_admin LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEROLE NOCREATEDB NOREPLICATION;
  END IF;

  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agency_runtime') THEN
    CREATE ROLE agency_runtime LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEROLE NOCREATEDB NOREPLICATION;
  END IF;

  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'schema_reader') THEN
    CREATE ROLE schema_reader LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEROLE NOCREATEDB NOREPLICATION;
  END IF;

  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'report_worker') THEN
    CREATE ROLE report_worker NOLOGIN NOSUPERUSER BYPASSRLS NOCREATEROLE NOCREATEDB NOREPLICATION;
  END IF;

  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'maintenance_owner') THEN
    CREATE ROLE maintenance_owner NOLOGIN NOSUPERUSER BYPASSRLS NOCREATEROLE NOCREATEDB NOREPLICATION;
  END IF;

  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'registry_reader') THEN
    CREATE ROLE registry_reader NOLOGIN NOSUPERUSER BYPASSRLS NOCREATEROLE NOCREATEDB NOREPLICATION;
  END IF;
END $$;

-- Ownership transfer of a function to a role requires membership in that
-- role. postgres is the migration runner and is the owner of the existing
-- definers; grant the new roles TO postgres so ALTER ... OWNER works on
-- Supabase, where postgres is CREATEROLE but not a superuser.
GRANT report_worker TO postgres;
GRANT maintenance_owner TO postgres;
GRANT registry_reader TO postgres;

GRANT USAGE ON SCHEMA public TO platform_admin, agency_runtime, schema_reader;
GRANT USAGE ON SCHEMA private TO platform_admin, agency_runtime, schema_reader,
  report_worker, maintenance_owner, registry_reader;
GRANT USAGE, CREATE ON SCHEMA private TO
  report_worker, maintenance_owner, registry_reader;

-- ---------------------------------------------------------------------------
-- 2. platform_admin: the admin REST surface, tenant health, and the
--    worker RPCs. Deliberately no DELETE on clients/audit tables.
-- ---------------------------------------------------------------------------

GRANT SELECT, INSERT, UPDATE ON public.clients TO platform_admin;
GRANT SELECT ON public.usage TO platform_admin;
GRANT SELECT ON public.project_migrations, public.schema_migrations TO platform_admin;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.frontend_origins TO platform_admin;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.origin_suffix_rules TO platform_admin;

GRANT INSERT, UPDATE ON public.admin_audit_log TO platform_admin;
GRANT USAGE, SELECT ON SEQUENCE public.admin_audit_log_id_seq TO platform_admin;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.tenant_quarantine TO platform_admin;

GRANT SELECT ON public.feature_schema_versions TO platform_admin;
GRANT SELECT, INSERT, UPDATE ON public.tenant_schema_contracts TO platform_admin;

-- RLS: platform_admin is NOBYPASSRLS, so each table needs a policy. The
-- admin surface is the provisioning/operational plane; these policies are
-- deliberately global because a registry/audit table has no tenant owner.
DROP POLICY IF EXISTS clients_platform_admin ON public.clients;
CREATE POLICY clients_platform_admin ON public.clients
  FOR ALL TO platform_admin USING (true) WITH CHECK (true);

DROP POLICY IF EXISTS usage_platform_admin ON public.usage;
CREATE POLICY usage_platform_admin ON public.usage
  FOR SELECT TO platform_admin USING (true);

DROP POLICY IF EXISTS frontend_origins_platform_admin ON public.frontend_origins;
CREATE POLICY frontend_origins_platform_admin ON public.frontend_origins
  FOR ALL TO platform_admin USING (true) WITH CHECK (true);

DROP POLICY IF EXISTS origin_suffix_rules_platform_admin ON public.origin_suffix_rules;
CREATE POLICY origin_suffix_rules_platform_admin ON public.origin_suffix_rules
  FOR ALL TO platform_admin USING (true) WITH CHECK (true);

DROP POLICY IF EXISTS admin_audit_log_platform_admin ON public.admin_audit_log;
CREATE POLICY admin_audit_log_platform_admin_insert ON public.admin_audit_log
  FOR INSERT TO platform_admin WITH CHECK (true);
CREATE POLICY admin_audit_log_platform_admin_update ON public.admin_audit_log
  FOR UPDATE TO platform_admin USING (true) WITH CHECK (true);

DROP POLICY IF EXISTS tenant_quarantine_platform_admin ON public.tenant_quarantine;
CREATE POLICY tenant_quarantine_platform_admin ON public.tenant_quarantine
  FOR ALL TO platform_admin USING (true) WITH CHECK (true);

DROP POLICY IF EXISTS tenant_schema_contracts_platform_admin ON public.tenant_schema_contracts;
CREATE POLICY tenant_schema_contracts_platform_admin ON public.tenant_schema_contracts
  FOR ALL TO platform_admin USING (true) WITH CHECK (true);

DROP POLICY IF EXISTS feature_schema_versions_platform_admin ON public.feature_schema_versions;
CREATE POLICY feature_schema_versions_platform_admin ON public.feature_schema_versions
  FOR SELECT TO platform_admin USING (true);

-- schema_reader: read-only CI credential for `cmd/migrate check` and
-- the scheduled drift monitor. It cannot DDL, write a ledger, or reach
-- agency/tenant business tables.
GRANT SELECT ON public.schema_migrations,
  public.project_migrations TO schema_reader;
DROP POLICY IF EXISTS schema_migrations_schema_reader ON public.schema_migrations;
CREATE POLICY schema_migrations_schema_reader ON public.schema_migrations
  FOR SELECT TO schema_reader USING (true);
DROP POLICY IF EXISTS project_migrations_schema_reader ON public.project_migrations;
CREATE POLICY project_migrations_schema_reader ON public.project_migrations
  FOR SELECT TO schema_reader USING (true);
DROP POLICY IF EXISTS project_migrations_platform_admin ON public.project_migrations;
CREATE POLICY project_migrations_platform_admin ON public.project_migrations
  FOR SELECT TO platform_admin USING (true);

-- ---------------------------------------------------------------------------
-- 3. agency_runtime: the DFD agency plane only. These tables are
--    single-tenant and have no RLS; 082 revoked them from app_runtime so
--    tenant SQL could not mint an agency key or reset a SUPERADMIN.
-- ---------------------------------------------------------------------------

DO $$
DECLARE
  t text;
  agency_tables text[] := ARRAY[
    'users', 'leads', 'packages', 'promos', 'orders', 'payments',
    'order_notes', 'order_resources', 'projects', 'project_images',
    'hosting', 'articles', 'contracts', 'order_milestones',
    'milestone_views', 'order_activities', 'client_requests',
    'audit_logs', 'global_settings', 'api_keys', 'agent_events',
    'webhook_subscriptions', 'webhook_deliveries', 'idempotency_keys',
    'login_otps', 'signup_requests'
  ];
BEGIN
  FOREACH t IN ARRAY agency_tables LOOP
    IF to_regclass('public.' || t) IS NOT NULL THEN
      EXECUTE format(
        'GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO agency_runtime', t);
    END IF;
  END LOOP;
END $$;

DO $$
DECLARE
  s text;
  agency_sequences text[] := ARRAY[
    'users_id_seq', 'leads_id_seq', 'packages_id_seq', 'promos_id_seq',
    'order_notes_id_seq', 'order_resources_id_seq', 'projects_id_seq',
    'project_images_id_seq', 'hosting_id_seq', 'articles_id_seq',
    'order_milestones_id_seq', 'milestone_views_id_seq',
    'order_activities_id_seq', 'client_requests_id_seq',
    'audit_logs_id_seq', 'global_settings_id_seq', 'agent_events_id_seq',
    'webhook_deliveries_id_seq', 'login_otps_id_seq',
    'signup_requests_id_seq'
  ];
BEGIN
  FOREACH s IN ARRAY agency_sequences LOOP
    IF to_regclass('public.' || s) IS NOT NULL THEN
      EXECUTE format(
        'GRANT USAGE, SELECT ON SEQUENCE public.%I TO agency_runtime', s);
    END IF;
  END LOOP;
END $$;

-- ---------------------------------------------------------------------------
-- 4. Report-job worker. The claim/complete/fail transitions cross tenants
--    over a FORCE-RLS table, so they get a definer owner rather than a
--    login role. platform_admin executes; it cannot read the table.
-- ---------------------------------------------------------------------------

GRANT SELECT, INSERT, UPDATE, DELETE ON public.report_jobs TO report_worker;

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
         expires_at = pg_catalog.now() + interval '7 days',
         updated_at = pg_catalog.now()
   WHERE j.id = p_id
     AND j.status = 'working';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n > 0;
END;
$function$;

CREATE OR REPLACE FUNCTION private.report_job_fail(
  p_id uuid, p_status text, p_error text)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n integer;
BEGIN
  IF p_status NOT IN ('pending', 'error', 'dead') THEN
    RAISE EXCEPTION 'invalid report job failure status %', p_status;
  END IF;
  UPDATE public.report_jobs j
     SET status = p_status,
         claimed_at = NULL,
         error = LEFT(COALESCE(p_error, ''), 2000),
         updated_at = pg_catalog.now()
   WHERE j.id = p_id
     AND j.status = 'working';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n > 0;
END;
$function$;

ALTER FUNCTION private.report_job_claim() OWNER TO report_worker;
ALTER FUNCTION private.report_job_complete(uuid, text, text, integer) OWNER TO report_worker;
ALTER FUNCTION private.report_job_fail(uuid, text, text) OWNER TO report_worker;

REVOKE ALL ON FUNCTION private.report_job_claim() FROM PUBLIC;
REVOKE ALL ON FUNCTION private.report_job_complete(uuid, text, text, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.report_job_fail(uuid, text, text) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION
  private.report_job_claim(),
  private.report_job_complete(uuid, text, text, integer),
  private.report_job_fail(uuid, text, text)
TO platform_admin;

-- ---------------------------------------------------------------------------
-- 5. Reminder/notification RPCs. The Go tickers used to run on the admin
--    pool because agent_reminders/notify_jobs are FORCE-RLS and a driver
--    has no single tenant GUC. These definers keep that cross-tenant work
--    inside delivery_worker (the same owner the Edge driver already uses).
-- ---------------------------------------------------------------------------

CREATE OR REPLACE FUNCTION private.complete_reminder_v2(
  p_id uuid, p_claimed_at timestamptz, p_status text)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n integer;
BEGIN
  IF p_status NOT IN ('sent', 'dead', 'cancelled') THEN
    RETURN false;
  END IF;
  UPDATE public.agent_reminders r
     SET status = p_status,
         claimed_at = NULL
   WHERE r.id = p_id
     AND r.status = 'sending'
     AND r.claimed_at = p_claimed_at;
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n > 0;
END;
$function$;

CREATE OR REPLACE FUNCTION private.bump_reminder(
  p_id uuid, p_claimed_at timestamptz, p_max_attempts integer)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n integer;
BEGIN
  UPDATE public.agent_reminders r
     SET attempts = r.attempts + 1,
         status = CASE WHEN r.attempts + 1 >= GREATEST(p_max_attempts, 1)
                       THEN 'dead' ELSE 'pending' END,
         claimed_at = NULL
   WHERE r.id = p_id
     AND r.status = 'sending'
     AND r.claimed_at = p_claimed_at;
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n > 0;
END;
$function$;

CREATE OR REPLACE FUNCTION private.enqueue_notification(
  p_tenant_id text, p_to text, p_text text)
RETURNS bigint
LANGUAGE sql
VOLATILE
SECURITY DEFINER
SET search_path = ''
AS $function$
  INSERT INTO public.notify_jobs (tenant_id, to_phone, text)
  VALUES (p_tenant_id, p_to, p_text)
  RETURNING id;
$function$;

CREATE OR REPLACE FUNCTION private.hold_notification(
  p_id bigint, p_interval interval)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n integer;
BEGIN
  UPDATE public.notify_jobs j
     SET read_ct = GREATEST(j.read_ct - 1, 0),
         vt = pg_catalog.now() + p_interval
   WHERE j.id = p_id
     AND j.archived_at IS NULL;
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n > 0;
END;
$function$;

-- The Go drain needs the tenant id to apply its in-process quarantine
-- fence; the Edge driver's older claim_notifications payload stays as-is.
CREATE OR REPLACE FUNCTION private.claim_notifications_v2(
  p_limit integer DEFAULT 20,
  p_vt    interval DEFAULT interval '60 seconds')
RETURNS SETOF jsonb
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
BEGIN
  RETURN QUERY
  WITH ready AS (
    SELECT j.id
      FROM public.notify_jobs j
     WHERE j.archived_at IS NULL
       AND j.vt <= pg_catalog.now()
       AND NOT EXISTS (SELECT 1 FROM public.tenant_quarantine q
                        WHERE q.tenant_id = j.tenant_id)
     ORDER BY j.id
     LIMIT GREATEST(p_limit, 0)
     FOR UPDATE SKIP LOCKED
  ), claimed AS (
    UPDATE public.notify_jobs j
       SET read_ct = j.read_ct + 1,
           vt = pg_catalog.now() + p_vt
      FROM ready
     WHERE j.id = ready.id
    RETURNING j.id, j.tenant_id, j.to_phone, j.text, j.read_ct
  )
  SELECT pg_catalog.jsonb_build_object(
    'id',        c.id,
    'tenant_id', c.tenant_id,
    'to',        c.to_phone,
    'text',      c.text,
    'read_ct',   c.read_ct
  )
  FROM claimed c;
END;
$function$;

ALTER FUNCTION private.complete_reminder_v2(uuid, timestamptz, text) OWNER TO delivery_worker;
ALTER FUNCTION private.bump_reminder(uuid, timestamptz, integer) OWNER TO delivery_worker;
ALTER FUNCTION private.enqueue_notification(text, text, text) OWNER TO delivery_worker;
ALTER FUNCTION private.hold_notification(bigint, interval) OWNER TO delivery_worker;
ALTER FUNCTION private.claim_notifications_v2(integer, interval) OWNER TO delivery_worker;

REVOKE ALL ON FUNCTION private.complete_reminder_v2(uuid, timestamptz, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.bump_reminder(uuid, timestamptz, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.enqueue_notification(text, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.hold_notification(bigint, interval) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.claim_notifications_v2(integer, interval) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION
  private.complete_reminder_v2(uuid, timestamptz, text),
  private.bump_reminder(uuid, timestamptz, integer),
  private.enqueue_notification(text, text, text),
  private.hold_notification(bigint, interval),
  private.claim_notifications_v2(integer, interval)
TO app_runtime;

-- The existing claim/ack/release RPCs were granted only to delivery_caller.
-- The Go tickers now call them on the runtime credential.
GRANT EXECUTE ON FUNCTION
  private.claim_due_reminders(integer),
  private.release_reminder(uuid, timestamptz),
  private.push_subscriptions_for(text, text),
  private.push_subscription_touch(text, text),
  private.push_subscription_gone(text, text),
  private.claim_notifications(integer, interval),
  private.delete_notification(bigint),
  private.archive_notification(bigint)
TO app_runtime;

-- enqueue_notification runs as delivery_worker. 031 granted SELECT/UPDATE/
-- DELETE for the consumer; INSERT is added here for the producer path.
GRANT INSERT ON public.notify_jobs TO delivery_worker;
GRANT USAGE, SELECT ON SEQUENCE public.notify_jobs_id_seq TO delivery_worker;

-- ---------------------------------------------------------------------------
-- 6. Retention. The Go janitor moves off the admin pool; this definer can
--    only delete data older than the fixed cutoffs. Audit rows remain
--    purgeable only through this owner (the 099 trigger is widened to it).
-- ---------------------------------------------------------------------------

GRANT SELECT, DELETE ON
  public.staff_sessions, public.agent_reminders, public.admin_audit_log,
  public.login_otps, public.signup_requests,
  public.webhook_deliveries, public.agent_events, public.report_jobs,
  public.notify_jobs, public.report_objects, public.audit_logs,
  public.push_subscriptions, public.api_keys,
  public.usage, public.events, public.user_states, public.app_states,
  public.sessions
TO maintenance_owner;

GRANT EXECUTE ON FUNCTION private.purge_auth_audit(timestamptz) TO maintenance_owner;

CREATE OR REPLACE FUNCTION public.admin_audit_log_guard()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    -- Retention/refresh by the owner roles only. The admin DSN is already
    -- the highest-trust credential; maintenance_owner owns the one
    -- fixed-cutoff purge function. No runtime role may erase history.
    IF current_user IN ('postgres', 'maintenance_owner') THEN
      RETURN OLD;
    END IF;
    RAISE EXCEPTION 'admin_audit_log is append-only';
  END IF;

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

CREATE OR REPLACE FUNCTION private.maintenance_tick()
RETURNS TABLE(table_name text, deleted bigint)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n bigint;
BEGIN
  DELETE FROM public.staff_sessions
   WHERE expires_at < pg_catalog.now() - interval '7 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'staff_sessions'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.agent_reminders
   WHERE status = 'sent' AND created_at < pg_catalog.now() - interval '90 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'agent_reminders_sent'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.agent_reminders
   WHERE status = 'dead' AND created_at < pg_catalog.now() - interval '30 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'agent_reminders_dead'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.admin_audit_log
   WHERE occurred_at < pg_catalog.now() - interval '365 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'admin_audit_log'; deleted := v_n; RETURN NEXT;

  SELECT private.purge_auth_audit(pg_catalog.now() - interval '365 days')
    INTO v_n;
  table_name := 'auth_audit_log'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.login_otps
   WHERE expires_at < pg_catalog.now() - interval '1 day';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'login_otps'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.signup_requests
   WHERE (consumed_at IS NOT NULL OR expires_at < pg_catalog.now())
     AND created_at < pg_catalog.now() - interval '1 day';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'signup_requests'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.webhook_deliveries
   WHERE created_at < pg_catalog.now() - interval '90 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'webhook_deliveries'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.agent_events
   WHERE processed_at IS NOT NULL
     AND processed_at < pg_catalog.now() - interval '90 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'agent_events'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.report_jobs
   WHERE expires_at IS NOT NULL
     AND expires_at < pg_catalog.now() - interval '7 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'report_jobs'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.notify_jobs
   WHERE archived_at IS NOT NULL
     AND archived_at < pg_catalog.now() - interval '14 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'notify_jobs'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.report_objects
   WHERE expires_at < pg_catalog.now() - interval '1 day';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'report_objects'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.audit_logs
   WHERE created_at < pg_catalog.now() - interval '365 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'audit_logs'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.push_subscriptions
   WHERE last_used_at < pg_catalog.now() - interval '365 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'push_subscriptions'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.api_keys
   WHERE revoked_at IS NOT NULL
     AND revoked_at < pg_catalog.now() - interval '90 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'api_keys'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.user_states
   WHERE update_time < pg_catalog.now() - interval '180 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'user_states'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.app_states
   WHERE update_time < pg_catalog.now() - interval '180 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'app_states'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.sessions s
   WHERE s.update_time < pg_catalog.now() - interval '180 days'
     AND NOT EXISTS (SELECT 1 FROM public.events e
                      WHERE e.app_name = s.app_name
                        AND e.user_id = s.user_id
                        AND e.session_id = s.id
                        AND e."timestamp" >= pg_catalog.now() - interval '180 days');
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'sessions'; deleted := v_n; RETURN NEXT;

  RETURN;
END;
$function$;

ALTER FUNCTION private.maintenance_tick() OWNER TO maintenance_owner;
REVOKE ALL ON FUNCTION private.maintenance_tick() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION private.maintenance_tick() TO platform_admin;

COMMENT ON FUNCTION private.maintenance_tick() IS
  'Fixed-cutoff retention purge. platform_admin may execute it but cannot DELETE audit rows directly.';
