-- 115_telemetry_daily.sql — shared telemetry rollup + read-only project probes.
--
-- Telemetry is platform-owned (internal/agency/telemetry), projects never
-- implement it. Projects appear automatically: every `project_%` schema with
-- a tenant_records table is one card. No per-project telemetry code.
--
-- What this migration does:
--   1. telemetry_daily: one row per (project_slug, day). Business counts are
--      backfillable from source history (orders/leads/audit_logs all carry
--      created_at), so 30-day graphs work from day one. Latency percentiles
--      accumulate going forward (Redis SLO only holds ~2h).
--   2. Agency telemetry reads project schemas read-only. Centrum sets
--      auto_grant=false so future tables never gain app_runtime DML; these
--      SELECT-only grants to agency_runtime (the DFD back-office pool) do not
--      change that — they are telemetry reads, not runtime writes.
--   3. Agency auth tables stay RLS-free (see 114); telemetry_daily follows the
--      same rule: handler role guards are the boundary.

CREATE TABLE IF NOT EXISTS public.telemetry_daily (
  project_slug TEXT NOT NULL,
  day          DATE NOT NULL,
  requests     BIGINT NOT NULL DEFAULT 0,
  errors       BIGINT NOT NULL DEFAULT 0,
  p50_ms       DOUBLE PRECISION,
  p95_ms       DOUBLE PRECISION,
  p99_ms       DOUBLE PRECISION,
  orders_count BIGINT NOT NULL DEFAULT 0,
  leads_count  BIGINT NOT NULL DEFAULT 0,
  revenue_paid NUMERIC NOT NULL DEFAULT 0,
  audit_count  BIGINT NOT NULL DEFAULT 0,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (project_slug, day)
);

CREATE INDEX IF NOT EXISTS idx_telemetry_daily_slug_day
  ON public.telemetry_daily (project_slug, day DESC);

-- 30-day graph support: gap-filled daily series scan created_at ranges.
-- orders + audit_logs already index created_at; leads/payments did not.
CREATE INDEX IF NOT EXISTS idx_leads_created_at ON public.leads (created_at);
CREATE INDEX IF NOT EXISTS idx_payments_created_at ON public.payments (created_at);
CREATE INDEX IF NOT EXISTS idx_projects_created_at ON public.projects (created_at);

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agency_runtime') THEN
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.telemetry_daily TO agency_runtime';
  END IF;
END $$;

-- Read-only telemetry probes into project schemas. Each grant is guarded by
-- to_regclass so a project that does not have the table is simply skipped
-- (its card reports "no data" instead of failing the whole overview).
DO $$
DECLARE
  tbl TEXT;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agency_runtime') THEN
    RETURN;
  END IF;
  IF to_regclass('project_centrum.tenant_records') IS NOT NULL THEN
    EXECUTE 'GRANT USAGE ON SCHEMA project_centrum TO agency_runtime';
  END IF;
  FOREACH tbl IN ARRAY ARRAY[
    'project_centrum.tenant_records',
    'project_centrum.sports_bookings',
    'project_centrum.sports_payments',
    'project_centrum.sports_staff_payments',
    'project_centrum.sports_members',
    'project_centrum.sports_customers',
    'project_centrum.sports_inventory',
    'project_centrum.sports_expenses'
  ] LOOP
    IF to_regclass(tbl) IS NOT NULL THEN
      EXECUTE format('GRANT SELECT ON %s TO agency_runtime', tbl);
    END IF;
  END LOOP;
END $$;
