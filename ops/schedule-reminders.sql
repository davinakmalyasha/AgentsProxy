-- ops/schedule-reminders.sql — pg_cron jobs for the PWA reminder path.
--
-- Installed 2026-10-15 on prod (extensions pg_cron 1.6.4 + pg_net 0.20.4
-- enabled first). Supersedes the reminder half of the historical
-- ops/schedule-delivery.sql; the notify drain is not installed.
--
-- Required Vault secrets (same values as the Edge Function environment):
--   delivery_functions_url  https://<project-ref>.functions.supabase.co/functions/v1
--   delivery_auth_token     shared secret, at least 32 characters
-- DELIVERY_AUTH_TOKEN on the Edge Function must exactly match the Vault
-- token. Missing, short, or non-HTTPS configuration makes the tick a no-op;
-- the publicly routable function is never called without its Bearer secret.
--
-- Jobs:
--   reminder-tick  */2 * * * *  probe-gated Edge invocation. Idle systems
--     spend one indexed query per tick and zero Edge invocations.
--   reaper-tick    */5 * * * *  hands back claims orphaned by a crashed
--     driver (10-minute window: slow-but-alive drivers are not robbed).
--
-- Verify locally: psql "$DATABASE_ADMIN_URL" -f ops/verify-schedule-delivery.sql
-- Removal: SELECT cron.unschedule('reminder-tick');
-- Rows stay pending by construction — unscheduling loses nothing.

CREATE OR REPLACE FUNCTION private.tick_due_reminders()
RETURNS integer
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
  v_due boolean;
  v_url text;
  v_tok text;
BEGIN
  SELECT private.any_reminders_due() INTO v_due;
  IF NOT v_due THEN
    RETURN 0;
  END IF;

  SELECT decrypted_secret INTO v_url
    FROM vault.decrypted_secrets WHERE name = 'delivery_functions_url';
  SELECT decrypted_secret INTO v_tok
    FROM vault.decrypted_secrets WHERE name = 'delivery_auth_token';
  v_url := rtrim(btrim(v_url), '/');

  -- Fail closed: no hardcoded project URL, no null/short Bearer token, and
  -- no plaintext or credential/query-bearing destination.
  IF v_url IS NULL OR v_tok IS NULL OR length(v_tok) < 32
     OR left(v_url, 8) <> 'https://' OR length(v_url) <= 8
     OR v_url ~ '[[:space:]?#@]' THEN
    RETURN 0;
  END IF;

  -- net.http_post(url, body, params, headers, timeout_ms). Headers are
  -- the FOURTH argument; passing them third silently sends query params.
  PERFORM net.http_post(
    v_url || '/deliver-reminders',
    '{}'::jsonb,
    '{}'::jsonb,
    jsonb_build_object(
      'Content-Type', 'application/json',
      'Authorization', 'Bearer ' || v_tok
    ),
    15000
  );
  RETURN 1;
END;
$$;
-- Ownership follows 031: driver-adjacent infrastructure stays postgres-owned.
-- cron executes as the scheduling owner; PUBLIC must not invoke the wrapper.
ALTER FUNCTION private.tick_due_reminders() OWNER TO postgres;
REVOKE ALL ON FUNCTION private.tick_due_reminders() FROM PUBLIC;

-- Re-running updates rather than duplicates the named jobs.
SELECT cron.unschedule(jobid) FROM cron.job
 WHERE jobname IN ('reminder-tick', 'reaper-tick');
SELECT cron.schedule('reminder-tick', '*/2 * * * *',
  $$SELECT private.tick_due_reminders()$$);
SELECT cron.schedule('reaper-tick', '*/5 * * * *',
  $$SELECT private.reap_stale_claims()$$);
