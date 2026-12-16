-- Local smoke test for ops/schedule-dblessing-reminders.sql.
--
-- LOCAL/SCRATCH REHEARSAL ONLY: pg_net/Vault are stubbed inside a
-- transaction, so this fails on a real Supabase database where the
-- net/vault schemas already exist, and it proves nothing about the
-- installed prod job. For production verification use the copy-paste
-- SQL in RUNBOOK.md §14 (clients preflight, cron.job, pg_proc, Vault
-- secret names, manual curl, net._http_response, audit freshness).
--
-- The wrapper body below is kept byte-identical to the ops file so
-- Vault URL validation, worker-token headers, and fail-closed behavior
-- have executable coverage locally.
--
--   psql "$DATABASE_ADMIN_URL" -f ops/verify-schedule-dblessing-reminders.sql

\set ON_ERROR_STOP on

BEGIN;

CREATE SCHEMA IF NOT EXISTS net;
CREATE TABLE net._http_response (
  id bigserial PRIMARY KEY,
  url text NOT NULL,
  headers jsonb NOT NULL,
  status_code integer NOT NULL
);
CREATE FUNCTION net.http_post(
  url text, body jsonb DEFAULT '{}'::jsonb, params jsonb DEFAULT '{}'::jsonb,
  headers jsonb DEFAULT '{}'::jsonb, timeout_milliseconds integer DEFAULT 5000
) RETURNS bigint LANGUAGE plpgsql AS $$
DECLARE v_id bigint;
BEGIN
  INSERT INTO net._http_response(url, headers, status_code)
  VALUES (url, headers, 200) RETURNING id INTO v_id;
  RETURN v_id;
END $$;

CREATE SCHEMA IF NOT EXISTS vault;
CREATE TABLE vault.decrypted_secrets (name text PRIMARY KEY, decrypted_secret text);
INSERT INTO vault.decrypted_secrets(name, decrypted_secret) VALUES
  ('scheduled_worker_url', 'https://backend.example'),
  ('scheduled_worker_token', repeat('s', 64))
ON CONFLICT (name) DO UPDATE SET decrypted_secret = EXCLUDED.decrypted_secret;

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

\echo '--- 1. configured Vault secrets: one scheduled call with token header ---'
SELECT private.tick_dblessing_reminders() AS tick;
DO $$
DECLARE
  v_url text;
  v_headers jsonb;
  v_n int;
BEGIN
  SELECT count(*) INTO v_n FROM net._http_response;
  IF v_n <> 1 THEN
    RAISE EXCEPTION 'expected one scheduled call, got %', v_n;
  END IF;
  SELECT url, headers INTO v_url, v_headers FROM net._http_response ORDER BY id DESC LIMIT 1;
  IF v_url <> 'https://backend.example/v1/internal/scheduled/dblessing/reminders' THEN
    RAISE EXCEPTION 'unexpected scheduled URL %', v_url;
  END IF;
  IF (v_headers ->> 'X-Scheduled-Worker-Token') <> repeat('s', 64) THEN
    RAISE EXCEPTION 'scheduled token header missing';
  END IF;
  IF (v_headers ->> 'Content-Type') <> 'application/json' THEN
    RAISE EXCEPTION 'content type header missing';
  END IF;
  RAISE NOTICE 'OK: called % with the Vault scheduled token', v_url;
END $$;

\echo ''
\echo '--- 2. missing/short token and invalid URLs fail closed ---'
UPDATE vault.decrypted_secrets SET decrypted_secret = NULL WHERE name = 'scheduled_worker_token';
SELECT private.tick_dblessing_reminders() AS missing_token_tick;
UPDATE vault.decrypted_secrets SET decrypted_secret = 'short' WHERE name = 'scheduled_worker_token';
SELECT private.tick_dblessing_reminders() AS short_token_tick;
UPDATE vault.decrypted_secrets SET decrypted_secret = repeat('s', 64) WHERE name = 'scheduled_worker_token';
UPDATE vault.decrypted_secrets SET decrypted_secret = 'http://backend.example' WHERE name = 'scheduled_worker_url';
SELECT private.tick_dblessing_reminders() AS insecure_url_tick;
UPDATE vault.decrypted_secrets SET decrypted_secret = 'https://backend.example/path?token=leak' WHERE name = 'scheduled_worker_url';
SELECT private.tick_dblessing_reminders() AS path_url_tick;
DO $$
DECLARE v_n int;
BEGIN
  SELECT count(*) INTO v_n FROM net._http_response;
  IF v_n <> 1 THEN
    RAISE EXCEPTION 'misconfigured dblessing scheduler made extra HTTP calls: %', v_n;
  END IF;
  RAISE NOTICE 'OK: invalid dblessing scheduler configuration made no HTTP call';
END $$;

ROLLBACK;

\echo ''
\echo 'PASS: dblessing reminder tick URL/token headers and fail-closed configuration.'
