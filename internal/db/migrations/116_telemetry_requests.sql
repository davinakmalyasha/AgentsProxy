-- 116_telemetry_requests.sql — per-project backend request telemetry.
--
-- Telemetry stays platform-owned: one code path, every project auto-included.
-- This migration adds what the request log needs:
--   1. telemetry_events: durable 5xx samples (method, redacted path, status,
--      duration, request_id) per project. Volume is bounded by rarity: only
--      server errors are stored, and a 90-day opportunistic purge runs on
--      each insert. Live recent requests (any status) additionally live in an
--      in-process ring; the API merges both.
--   2. telemetry_daily.buckets: per-day latency histogram per project so the
--      30-day API-traffic graphs survive the 2h Redis TTL. Counts stay exact
--      (incremental); percentiles are bucket-approximate like the SLO report.
--   3. Grants for BOTH runtimes: the proxy plane flushes on app_runtime,
--      the agency plane on agency_runtime. Same database, same table.
--   4. Like the other agency tables (see 114), these stay RLS-free: handler
--      role guards (SUPERADMIN-only reads) are the boundary.

CREATE TABLE IF NOT EXISTS public.telemetry_events (
  id           BIGSERIAL PRIMARY KEY,
  project_slug TEXT NOT NULL,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  method       TEXT NOT NULL,
  path         TEXT NOT NULL,
  status       INTEGER NOT NULL,
  duration_ms  BIGINT NOT NULL DEFAULT 0,
  request_id   TEXT
);

CREATE INDEX IF NOT EXISTS idx_telemetry_events_slug_created
  ON public.telemetry_events (project_slug, created_at DESC);

ALTER TABLE public.telemetry_daily ADD COLUMN IF NOT EXISTS buckets BIGINT[];

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agency_runtime') THEN
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.telemetry_events TO agency_runtime';
    EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.telemetry_events_id_seq TO agency_runtime';
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.telemetry_daily TO agency_runtime';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_runtime') THEN
    EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON public.telemetry_events TO app_runtime';
    EXECUTE 'GRANT USAGE, SELECT ON SEQUENCE public.telemetry_events_id_seq TO app_runtime';
    EXECUTE 'GRANT SELECT, INSERT, UPDATE ON public.telemetry_daily TO app_runtime';
  END IF;
END $$;
