-- 117_agency_auth_rls_repair_2.sql — re-assert RLS-free agency tables.
--
-- Repeat of 114: production showed fresh RLS violations on INSERT into
-- public.audit_logs ("audit write failed") and public.telemetry_daily
-- ("slo daily persist failed") with zero code changes enabling RLS.
-- Same out-of-band pattern as the users incident in 114: RLS gets switched
-- on outside migrations (dashboard toggles do this silently), and with no
-- policy for the runtime roles every INSERT fails loudly while SELECTs
-- silently return nothing.
--
-- Agency access control lives in handler role guards, not RLS. This
-- migration turns RLS back off on every agency table and re-asserts the
-- runtime grants. It is a no-op where RLS is already off. Do NOT enable RLS
-- on these tables from the dashboard; if row-level isolation is ever wanted
-- here, it must come with permissive policies for agency_runtime AND
-- app_runtime plus regression coverage.
ALTER TABLE public.users DISABLE ROW LEVEL SECURITY;
ALTER TABLE public.login_otps DISABLE ROW LEVEL SECURITY;
ALTER TABLE public.signup_requests DISABLE ROW LEVEL SECURITY;
ALTER TABLE public.audit_logs DISABLE ROW LEVEL SECURITY;
ALTER TABLE public.telemetry_daily DISABLE ROW LEVEL SECURITY;
ALTER TABLE public.telemetry_events DISABLE ROW LEVEL SECURITY;

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agency_runtime') THEN
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.users TO agency_runtime';
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.login_otps TO agency_runtime';
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.signup_requests TO agency_runtime';
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.audit_logs TO agency_runtime';
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.telemetry_daily TO agency_runtime';
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.telemetry_events TO agency_runtime';
    IF to_regclass('public.users_id_seq') IS NOT NULL THEN
      EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.users_id_seq TO agency_runtime';
    END IF;
    IF to_regclass('public.login_otps_id_seq') IS NOT NULL THEN
      EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.login_otps_id_seq TO agency_runtime';
    END IF;
    IF to_regclass('public.signup_requests_id_seq') IS NOT NULL THEN
      EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.signup_requests_id_seq TO agency_runtime';
    END IF;
    IF to_regclass('public.audit_logs_id_seq') IS NOT NULL THEN
      EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.audit_logs_id_seq TO agency_runtime';
    END IF;
    IF to_regclass('public.telemetry_daily_id_seq') IS NOT NULL THEN
      EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.telemetry_daily_id_seq TO agency_runtime';
    END IF;
    IF to_regclass('public.telemetry_events_id_seq') IS NOT NULL THEN
      EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.telemetry_events_id_seq TO agency_runtime';
    END IF;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_runtime') THEN
    EXECUTE 'GRANT SELECT, INSERT, UPDATE ON public.telemetry_daily TO app_runtime';
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.telemetry_events TO app_runtime';
    IF to_regclass('public.telemetry_events_id_seq') IS NOT NULL THEN
      EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.telemetry_events_id_seq TO app_runtime';
    END IF;
  END IF;
END $$;
