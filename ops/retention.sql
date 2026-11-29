-- retention.sql - one-time environment setup for Supabase-hosted
-- retention (pg_cron). Mirrors ops/schedule-delivery.sql's contract:
-- deliberately NOT a migration (references pg_cron, which only exists
-- on the hosted project, and schedules by wall-clock).
--
-- WHY: the Go janitor in cmd/server/main.go only runs on long-lived
-- hosts. On Vercel (BACKGROUND_TICKERS=false) nothing is ever deleted, and
-- these tables grow forever:
--   usage               one row per LLM call, every tenant (biggest table)
--   events/sessions     ADK transcripts, never pruned by any janitor
--   notify_jobs         archived rows kept forever
--   report_objects      sweeper misses (backstop only; the sweeper owns it)
--   tombstoned ledgers  preserved by design (046/051) — NOT purged here
--
-- Run ONCE per environment, AFTER migrations have been applied:
--
--   psql "$DATABASE_ADMIN_URL" -f ops/retention.sql
--
-- Local dev (Laragon) does not need this: the Go janitor owns the 3
-- small tables there. Keep the Go janitor as the local fallback.
--
-- Installed on prod 2026-10-18 (first scheduled run 2026-10-19
-- 03:17 UTC, succeeded, full 7-row report). First-run fix lives in §2
-- (unschedule by jobid lookup).

-- ---------------------------------------------------------------------------
-- 1. The tick. Batched deletes: an unbounded DELETE on a large table
--    holds locks for its whole duration and emits one huge WAL spike.
--    ctid batches of 5000 keep each statement short; the loop continues
--    until a batch comes back short.
-- ---------------------------------------------------------------------------
CREATE OR REPLACE FUNCTION private.retention_tick()
RETURNS TABLE(table_name text, deleted bigint)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = '' AS $$
DECLARE
  v_n bigint;
  v_batch bigint;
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

  -- usage: batched, this is the biggest table in the system.
  v_n := 0;
  LOOP
    DELETE FROM public.usage WHERE ctid IN (
      SELECT ctid FROM public.usage
       WHERE created_at < pg_catalog.now() - interval '400 days'
       LIMIT 5000);
    GET DIAGNOSTICS v_batch = ROW_COUNT;
    v_n := v_n + v_batch;
    EXIT WHEN v_batch < 5000;
  END LOOP;
  table_name := 'usage'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.notify_jobs
   WHERE archived_at IS NOT NULL
     AND archived_at < pg_catalog.now() - interval '14 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'notify_jobs'; deleted := v_n; RETURN NEXT;

  -- events: batched like usage. 180 days keeps half a year of agent
  -- transcripts; tighten per product decision, never silently.
  v_n := 0;
  LOOP
    DELETE FROM public.events WHERE ctid IN (
      SELECT ctid FROM public.events
       WHERE "timestamp" < pg_catalog.now() - interval '180 days'
       LIMIT 5000);
    GET DIAGNOSTICS v_batch = ROW_COUNT;
    v_n := v_n + v_batch;
    EXIT WHEN v_batch < 5000;
  END LOOP;
  table_name := 'events'; deleted := v_n; RETURN NEXT;

  -- Backstop only: the Go sweeper owns expired manifests. This catches
  -- rows the sweeper missed (e.g. RLS-blind periods pre-053).
  DELETE FROM public.report_objects
   WHERE expires_at < pg_catalog.now() - interval '1 day';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'report_objects'; deleted := v_n; RETURN NEXT;

  -- Admin audit: 365 days. The trigger permits DELETE only for the
  -- postgres owner (this definer function), so a compromised runtime
  -- role cannot erase its own trace.
  DELETE FROM public.admin_audit_log
   WHERE occurred_at < pg_catalog.now() - interval '365 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'admin_audit_log'; deleted := v_n; RETURN NEXT;

  -- Login audit: 365 days. Hashed subjects only, no raw addresses.
  SELECT private.purge_auth_audit(pg_catalog.now() - interval '365 days')
    INTO v_n;
  table_name := 'auth_audit_log'; deleted := v_n; RETURN NEXT;

  -- Expired OTP rows and abandoned/consumed signups contain password
  -- hashes and email addresses. Keep only a short forensic window.
  DELETE FROM public.login_otps
   WHERE expires_at < pg_catalog.now() - interval '1 day';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'login_otps'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.signup_requests
   WHERE (consumed_at IS NOT NULL OR expires_at < pg_catalog.now())
     AND created_at < pg_catalog.now() - interval '1 day';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'signup_requests'; deleted := v_n; RETURN NEXT;

  -- Outbox delivery rows and processed events otherwise grow forever.
  DELETE FROM public.webhook_deliveries
   WHERE created_at < pg_catalog.now() - interval '90 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'webhook_deliveries'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.agent_events
   WHERE processed_at IS NOT NULL
     AND processed_at < pg_catalog.now() - interval '90 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'agent_events'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.audit_logs
   WHERE created_at < pg_catalog.now() - interval '365 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'audit_logs'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.report_jobs
   WHERE expires_at IS NOT NULL
     AND expires_at < pg_catalog.now() - interval '7 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'report_jobs'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.push_subscriptions
   WHERE last_used_at < pg_catalog.now() - interval '365 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'push_subscriptions'; deleted := v_n; RETURN NEXT;

  DELETE FROM public.api_keys
   WHERE revoked_at IS NOT NULL
     AND revoked_at < pg_catalog.now() - interval '90 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'api_keys'; deleted := v_n; RETURN NEXT;

  -- ADK session/event/state transcript retention. Events are the largest;
  -- sessions and per-user state must not outlive them indefinitely.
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

  SELECT private.agent_approval_retention() INTO v_n;
  table_name := 'agent_tool_approvals'; deleted := v_n; RETURN NEXT;

  -- Hashed MFA bootstrap capabilities are useful only for their short TTL.
  DELETE FROM public.staff_mfa_enrollment_capabilities
   WHERE expires_at < pg_catalog.now() - interval '1 day'
      OR (consumed_at IS NOT NULL
          AND consumed_at < pg_catalog.now() - interval '90 days');
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'staff_mfa_enrollment_capabilities'; deleted := v_n; RETURN NEXT;

  -- Reservation audit follows usage retention; active unknown-spend rows for
  -- closed months must not accumulate forever.
  DELETE FROM public.quota_reservations
   WHERE billing_month < (pg_catalog.now() - interval '400 days')::date;
  GET DIAGNOSTICS v_n = ROW_COUNT;
  table_name := 'quota_reservations'; deleted := v_n; RETURN NEXT;

  RETURN;
END;
$$;
ALTER FUNCTION private.retention_tick() OWNER TO postgres;
REVOKE ALL ON FUNCTION private.retention_tick() FROM PUBLIC;

-- ---------------------------------------------------------------------------
-- 2. Schedule. Remove first so re-running is idempotent. Unschedule-by-
--    lookup, not cron.unschedule('name'): the name form RAISES on a
--    missing job (XX000 "could not find valid entry"), which would make
--    the first run fail; the jobid form over zero rows is a no-op.
--
--    pg_cron evaluates the schedule in the DATABASE timezone — UTC on
--    Supabase, NOT the project's local WIB. The first install used
--    '17 3 * * *' believing it meant 03:17 local; it fired at 03:17 UTC
--    (10:17 WIB, mid-morning). 20:17 UTC = 03:17 WIB, off-peak, and off
--    the :00/:05 marks every other job uses.
-- ---------------------------------------------------------------------------
SELECT cron.unschedule(jobid) FROM cron.job WHERE jobname = 'retention-tick';
SELECT cron.schedule('retention-tick', '17 20 * * *', $$SELECT private.retention_tick()$$);

-- ---------------------------------------------------------------------------
-- 3. Show what got installed.
-- ---------------------------------------------------------------------------
SELECT jobname, schedule, active FROM cron.job WHERE jobname = 'retention-tick';
