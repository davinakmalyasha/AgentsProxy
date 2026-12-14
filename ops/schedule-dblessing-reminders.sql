-- schedule-dblessing-reminders.sql — daily pg_cron tick for the
-- D'Blessing Kost reminder generator. The generator itself (stage
-- matrix, ledger claims, email/inbox delivery) lives in Go:
-- projects/dblessing/backend/reminders. This script only installs
-- the trigger: pg_cron -> pg_net -> POST /v1/internal/scheduled/
-- dblessing/reminders with the X-Scheduled-Worker-Token header.
--
-- Setup per environment (once):
--   select vault.create_secret('<https-backend-origin>', 'scheduled_worker_url');
--   select vault.create_secret('<SCHEDULED_WORKER_TOKEN>', 'scheduled_worker_token');
-- The token must match the backend env SCHEDULED_WORKER_TOKEN
-- (>= 32 chars, distinct from REPORT_WORKER_TOKEN). While either
-- secret is missing/invalid the tick is a no-op (RETURN 0) — never
-- an open call. The backend endpoint is dark (503) until the env
-- var is set, so applying this script before setting the env is
-- safe but useless; set env + Vault first, then apply.
--
-- Cadence: daily 00:00 UTC = 07:00 WIB. The generator's date logic
-- is WIB-based (Asia/Jakarta); stages are date-granular, so the
-- time of day only needs to be after WIB midnight rollover.
-- pg_net is fire-and-forget: tick failures surface in Go logs and
-- net._http_response, not to cron. Alert on absence of the daily
-- 'reminder.run' system audit row (>25h) in dblessing_audit_log.
--
-- This is a manual per-environment script (like schedule-report-
-- jobs.sql), NOT a migration: it touches Vault/cron/net schemas
-- that only exist on the Supabase project, and per-env secrets
-- must never be baked into migration SQL.
--
-- Verify locally: curl -X POST -H "X-Scheduled-Worker-Token: $SCHEDULED_WORKER_TOKEN" \
--   https://<backend>/v1/internal/scheduled/dblessing/reminders

CREATE OR REPLACE FUNCTION private.tick_dblessing_reminders()
RETURNS integer
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
  v_url text;
  v_tok text;
BEGIN
  SELECT decrypted_secret INTO v_url FROM vault.decrypted_secrets WHERE name = 'scheduled_worker_url';
  SELECT decrypted_secret INTO v_tok FROM vault.decrypted_secrets WHERE name = 'scheduled_worker_token';
  v_url := btrim(v_url);
  v_tok := btrim(v_tok);
  IF v_url IS NULL OR v_tok IS NULL OR length(v_tok) < 32
     OR v_url !~ '^https://[^[:space:]/?#@]+$' THEN
    RETURN 0;
  END IF;
  PERFORM net.http_post(
    v_url || '/v1/internal/scheduled/dblessing/reminders',
    '{}'::jsonb,
    '{}'::jsonb,
    pg_catalog.jsonb_build_object(
      'Content-Type', 'application/json',
      'X-Scheduled-Worker-Token', v_tok),
    150000);
  RETURN 1;
END;
$$;

ALTER FUNCTION private.tick_dblessing_reminders() OWNER TO postgres;
REVOKE ALL ON FUNCTION private.tick_dblessing_reminders() FROM PUBLIC;

SELECT cron.unschedule(jobid) FROM cron.job WHERE jobname = 'dblessing-reminders-tick';
SELECT cron.schedule('dblessing-reminders-tick', '0 0 * * *', $$SELECT private.tick_dblessing_reminders()$$);
