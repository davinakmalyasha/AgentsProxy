-- 118_agency_tables_rls_free.sql — the whole agency plane stays RLS-free.
--
-- 114 and 117 repaired tables one incident at a time (users, then
-- audit_logs/telemetry_daily). Production then showed the same violation on
-- public.packages INSERTs: RLS keeps getting switched on out-of-band
-- (dashboard toggles do this silently), and with no policy for the runtime
-- roles every INSERT fails loudly while SELECTs silently return nothing
-- (empty lists that look like "no data yet").
--
-- This migration ends the whack-a-mole: it turns RLS off on every known
-- agency-plane table and re-asserts the agency_runtime grants in one place.
-- Handler role guards remain the access boundary — that is the design, and
-- RLS here only breaks writes with misleading symptoms.
--
-- NEVER enable RLS on these tables from the dashboard. If row-level
-- isolation is ever wanted, it must ship as a migration with permissive
-- policies for agency_runtime AND app_runtime plus regression coverage.
DO $$
DECLARE
  tbl TEXT;
  seq TEXT;
  tables TEXT[] := ARRAY[
    'users', 'login_otps', 'signup_requests', 'audit_logs',
    'leads', 'packages', 'promos', 'orders', 'payments',
    'order_notes', 'order_resources', 'projects', 'project_images',
    'hosting', 'articles', 'contracts', 'order_milestones',
    'milestone_views', 'order_activities', 'client_requests',
    'global_settings', 'api_keys', 'agent_events',
    'webhook_subscriptions', 'webhook_deliveries', 'idempotency_keys',
    'telemetry_daily', 'telemetry_events'
  ];
BEGIN
  FOREACH tbl IN ARRAY tables LOOP
    IF to_regclass('public.' || tbl) IS NOT NULL THEN
      EXECUTE format('ALTER TABLE public.%I DISABLE ROW LEVEL SECURITY', tbl);
      IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agency_runtime') THEN
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO agency_runtime', tbl);
      END IF;
      seq := tbl || '_id_seq';
      IF to_regclass('public.' || seq) IS NOT NULL THEN
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agency_runtime') THEN
          EXECUTE format('GRANT USAGE, SELECT ON SEQUENCE public.%I TO agency_runtime', seq);
        END IF;
      END IF;
    END IF;
  END LOOP;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_runtime') THEN
    EXECUTE 'GRANT SELECT, INSERT, UPDATE ON public.telemetry_daily TO app_runtime';
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.telemetry_events TO app_runtime';
    IF to_regclass('public.telemetry_events_id_seq') IS NOT NULL THEN
      EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.telemetry_events_id_seq TO app_runtime';
    END IF;
  END IF;
END $$;
