-- 114_agency_auth_rls_repair.sql — agency auth tables must stay RLS-free.
--
-- Incident (2026-11-30): POST /api/v1/auth/google returned 500 with
-- "new row violates row-level security policy for table users", and the
-- staff lookup before it silently found nothing. public.users had RLS
-- enabled out-of-band (no migration ever enables it there), with no policy
-- for agency_runtime: SELECTs silently returned zero rows — so password
-- login ALSO 401'd for every admin ("Invalid credentials") — while INSERTs
-- failed loudly. Agency access control lives in handler role guards, not
-- RLS; RLS on these tables breaks all auth with misleading symptoms.
--
-- This migration turns RLS back off on the three auth tables and
-- re-asserts the agency_runtime grants. It is a no-op where RLS was already
-- off. If RLS on these tables was intentional, do NOT re-enable it without
-- also adding permissive policies for agency_runtime AND auth_runtime,
-- plus regression coverage in internal/agency/authmod.

ALTER TABLE public.users DISABLE ROW LEVEL SECURITY;
ALTER TABLE public.login_otps DISABLE ROW LEVEL SECURITY;
ALTER TABLE public.signup_requests DISABLE ROW LEVEL SECURITY;

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agency_runtime') THEN
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.users TO agency_runtime';
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.login_otps TO agency_runtime';
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.signup_requests TO agency_runtime';
    IF to_regclass('public.users_id_seq') IS NOT NULL THEN
      EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.users_id_seq TO agency_runtime';
    END IF;
    IF to_regclass('public.login_otps_id_seq') IS NOT NULL THEN
      EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.login_otps_id_seq TO agency_runtime';
    END IF;
    IF to_regclass('public.signup_requests_id_seq') IS NOT NULL THEN
      EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.signup_requests_id_seq TO agency_runtime';
    END IF;
  END IF;
END $$;
