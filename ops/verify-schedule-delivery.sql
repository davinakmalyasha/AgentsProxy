-- Local smoke test for ops/schedule-reminders.sql.
--
-- pg_net/Vault are stubbed inside a transaction; the real probe and reaper
-- functions from the migration chain are exercised. The wrapper body below is
-- kept byte-identical to schedule-reminders.sql so URL/token validation and
-- the fourth-argument HTTP header contract have executable coverage.
--
--   psql "$DATABASE_ADMIN_URL" -f ops/verify-schedule-delivery.sql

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
  ('delivery_functions_url', 'https://example.supabase.co/functions/v1/'),
  ('delivery_auth_token', repeat('a', 64))
ON CONFLICT (name) DO UPDATE SET decrypted_secret = EXCLUDED.decrypted_secret;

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

  IF v_url IS NULL OR v_tok IS NULL OR length(v_tok) < 32
     OR left(v_url, 8) <> 'https://' OR length(v_url) <= 8
     OR v_url ~ '[[:space:]?#@]' THEN
    RETURN 0;
  END IF;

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

\echo '--- 1. reaper: pure SQL, no HTTP ---'
SELECT private.reap_stale_claims() AS reaped_stale_claims;

\echo ''
\echo '--- 2. idle gate: zero HTTP calls ---'
DELETE FROM agent_reminders WHERE text LIKE 'VERIFY-%';
SELECT private.tick_due_reminders() AS reminder_tick_id;
DO $$
DECLARE v_n int;
BEGIN
  SELECT count(*) INTO v_n FROM net._http_response;
  IF v_n <> 0 THEN
    RAISE EXCEPTION 'idle gate made % HTTP calls', v_n;
  END IF;
  RAISE NOTICE 'OK: idle system made zero HTTP calls';
END $$;

\echo ''
\echo '--- 3. due reminder: Vault HTTPS URL + Bearer token ---'
DO $$
DECLARE
  v_tenant text := 'verify-tick';
BEGIN
  INSERT INTO clients (name, tenant_id, token_hash, monthly_quota_tokens, status, vertical, features)
  VALUES ('verify', v_tenant, 'hash-verify', 1000, 'active', 'sports', ARRAY['records'])
  ON CONFLICT (tenant_id) DO NOTHING;
  INSERT INTO agent_reminders (tenant_id, chat_id, text, remind_at)
  VALUES (v_tenant, '1', 'VERIFY-REMINDER', now() - interval '1 minute');
END $$;

SELECT private.tick_due_reminders() AS reminder_tick_id;
DO $$
DECLARE
  v_url text;
  v_headers jsonb;
  v_n int;
BEGIN
  SELECT count(*) INTO v_n FROM net._http_response;
  IF v_n <> 1 THEN
    RAISE EXCEPTION 'expected one HTTP call, got %', v_n;
  END IF;
  SELECT url, headers INTO v_url, v_headers FROM net._http_response ORDER BY id DESC LIMIT 1;
  IF v_url <> 'https://example.supabase.co/functions/v1/deliver-reminders' THEN
    RAISE EXCEPTION 'unexpected delivery URL %', v_url;
  END IF;
  IF (v_headers ->> 'Authorization') <> ('Bearer ' || repeat('a', 64)) THEN
    RAISE EXCEPTION 'Bearer token was not sent in the fourth-argument headers';
  END IF;
  IF v_headers ->> 'Content-Type' <> 'application/json' THEN
    RAISE EXCEPTION 'content type header missing';
  END IF;
  RAISE NOTICE 'OK: called % with the Vault Bearer token', v_url;
END $$;

\echo ''
\echo '--- 4. missing/short token and invalid URL fail closed ---'
UPDATE vault.decrypted_secrets SET decrypted_secret = NULL WHERE name = 'delivery_auth_token';
SELECT private.tick_due_reminders() AS missing_token_tick;
UPDATE vault.decrypted_secrets SET decrypted_secret = 'too-short' WHERE name = 'delivery_auth_token';
SELECT private.tick_due_reminders() AS short_token_tick;
UPDATE vault.decrypted_secrets SET decrypted_secret = repeat('a', 64) WHERE name = 'delivery_auth_token';
UPDATE vault.decrypted_secrets SET decrypted_secret = 'http://example.invalid/functions/v1' WHERE name = 'delivery_functions_url';
SELECT private.tick_due_reminders() AS insecure_url_tick;
UPDATE vault.decrypted_secrets SET decrypted_secret = NULL WHERE name = 'delivery_functions_url';
SELECT private.tick_due_reminders() AS missing_url_tick;
DO $$
DECLARE v_n int;
BEGIN
  SELECT count(*) INTO v_n FROM net._http_response;
  IF v_n <> 1 THEN
    RAISE EXCEPTION 'misconfigured scheduler made extra HTTP calls: %', v_n;
  END IF;
  RAISE NOTICE 'OK: missing/short secrets and non-HTTPS URL made no HTTP call';
END $$;

DELETE FROM agent_reminders WHERE text LIKE 'VERIFY-%';
DELETE FROM clients WHERE tenant_id = 'verify-tick';
ROLLBACK;

\echo ''
\echo 'PASS: reminder probe, reaper, Vault URL, Bearer header, and fail-closed configuration.'
