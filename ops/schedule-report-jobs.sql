-- schedule-report-jobs.sql — pg_cron worker for deferred report builds
-- (migration 064). One job per minute, probe-gated like the reminder
-- tick: an idle system spends two indexed probes per tick and zero HTTP.
-- The reap UPDATE only runs when a probe says there is work (pending rows
-- or stale working rows); steady state takes no row locks and writes no WAL.
--
-- Setup per environment (once):
--   select vault.create_secret('<https-backend-origin>', 'report_worker_url');
--   select vault.create_secret('<REPORT_WORKER_TOKEN>', 'report_worker_token');
-- The token must match the backend env REPORT_WORKER_TOKEN. While either
-- secret is missing the tick is a no-op (RETURN 0) — never an open call.
--
-- The tick also reaps 'working' jobs orphaned by a crashed worker
-- (10-minute window) back to pending, mirroring reap_stale_claims.
-- Expired rows are never reaped into a claimable state.
--
-- Verify locally: psql "$DATABASE_ADMIN_URL" -f ops/verify-schedule-report-jobs.sql

CREATE OR REPLACE FUNCTION private.tick_report_jobs()
RETURNS integer
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
  v_url text;
  v_tok text;
BEGIN
  -- Idle fast path: two index probes (pending_idx, working_claimed_idx),
  -- no writes, no row locks. The reap below runs only when a probe finds
  -- work. Semantics match the old reap-first order: stale 'working' rows
  -- are still converted to pending before the build decision.
  IF NOT EXISTS (SELECT 1 FROM public.report_jobs WHERE status = 'pending' AND expires_at > pg_catalog.now())
     AND NOT EXISTS (SELECT 1 FROM public.report_jobs
                      WHERE status = 'working' AND expires_at > pg_catalog.now()
                        AND claimed_at < pg_catalog.now() - interval '10 minutes') THEN
    RETURN 0;
  END IF;

  UPDATE public.report_jobs
     SET status = 'pending', claimed_at = NULL, updated_at = pg_catalog.now()
   WHERE status = 'working' AND expires_at > pg_catalog.now()
     AND claimed_at < pg_catalog.now() - interval '10 minutes';

  IF NOT EXISTS (SELECT 1 FROM public.report_jobs WHERE status = 'pending' AND expires_at > pg_catalog.now()) THEN
    RETURN 0;
  END IF;

  SELECT decrypted_secret INTO v_url FROM vault.decrypted_secrets WHERE name = 'report_worker_url';
  SELECT decrypted_secret INTO v_tok FROM vault.decrypted_secrets WHERE name = 'report_worker_token';
  v_url := btrim(v_url);
  -- Missing/misconfigured secrets fail closed. Only an HTTPS origin is
  -- accepted; a path, query, fragment, userinfo or whitespace is rejected.
  IF v_url IS NULL OR v_tok IS NULL OR length(v_tok) < 32
     OR v_url !~ '^https://[^[:space:]/?#@]+$' THEN
    RETURN 0;
  END IF;

  PERFORM net.http_post(
    v_url || '/v1/internal/report-jobs/build',
    '{}'::jsonb,
    '{}'::jsonb,
    pg_catalog.jsonb_build_object(
      'Content-Type', 'application/json',
      'X-Report-Worker-Token', v_tok
    ),
    150000
  );
  RETURN 1;
END;
$$;
ALTER FUNCTION private.tick_report_jobs() OWNER TO postgres;
REVOKE ALL ON FUNCTION private.tick_report_jobs() FROM PUBLIC;
-- pg_cron executes the schedule as its owner; no PUBLIC invoke path remains.

SELECT cron.unschedule(jobid) FROM cron.job WHERE jobname = 'report-jobs-tick';
SELECT cron.schedule('report-jobs-tick', '* * * * *', $$SELECT private.tick_report_jobs()$$);

SELECT jobname, schedule, active FROM cron.job WHERE jobname = 'report-jobs-tick';
