-- Local smoke test for ops/schedule-report-jobs.sql.
--
-- pg_net/Vault are stubbed inside a transaction. The wrapper body below is
-- kept byte-identical to the ops file so expiry probes, Vault URL validation,
-- worker-token headers, and fail-closed behavior have executable coverage.
--
--   psql "$DATABASE_ADMIN_URL" -f ops/verify-schedule-report-jobs.sql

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
  ('report_worker_url', 'https://backend.example'),
  ('report_worker_token', repeat('b', 64))
ON CONFLICT (name) DO UPDATE SET decrypted_secret = EXCLUDED.decrypted_secret;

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
  IF NOT EXISTS (SELECT 1 FROM public.report_jobs
                  WHERE status = 'pending' AND expires_at > pg_catalog.now())
     AND NOT EXISTS (SELECT 1 FROM public.report_jobs
                      WHERE status = 'working' AND expires_at > pg_catalog.now()
                        AND claimed_at < pg_catalog.now() - interval '10 minutes') THEN
    RETURN 0;
  END IF;

  UPDATE public.report_jobs
     SET status = 'pending', claimed_at = NULL, updated_at = pg_catalog.now()
   WHERE status = 'working' AND expires_at > pg_catalog.now()
     AND claimed_at < pg_catalog.now() - interval '10 minutes';

  IF NOT EXISTS (SELECT 1 FROM public.report_jobs
                  WHERE status = 'pending' AND expires_at > pg_catalog.now()) THEN
    RETURN 0;
  END IF;

  SELECT decrypted_secret INTO v_url FROM vault.decrypted_secrets WHERE name = 'report_worker_url';
  SELECT decrypted_secret INTO v_tok FROM vault.decrypted_secrets WHERE name = 'report_worker_token';
  v_url := btrim(v_url);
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

INSERT INTO clients (name, tenant_id, token_hash, db_schema)
VALUES ('verify-report', 'verify-report', 'verify-report-hash', 'public');

\echo '--- 1. expired pending job: no worker invocation ---'
INSERT INTO report_jobs (tenant_id, from_date, to_date, kind, expires_at)
VALUES ('verify-report', current_date, current_date, 'semua', now() - interval '1 minute');
SELECT private.tick_report_jobs() AS expired_tick;
DO $$
DECLARE v_n int;
BEGIN
  SELECT count(*) INTO v_n FROM net._http_response;
  IF v_n <> 0 THEN
    RAISE EXCEPTION 'expired job triggered an HTTP call';
  END IF;
END $$;

\echo ''
\echo '--- 2. due job: Vault HTTPS origin + worker token header ---'
INSERT INTO report_jobs (tenant_id, from_date, to_date, kind, expires_at)
VALUES ('verify-report', current_date, current_date, 'semua', now() + interval '1 hour');
SELECT private.tick_report_jobs() AS due_tick;
DO $$
DECLARE
  v_url text;
  v_headers jsonb;
  v_n int;
BEGIN
  SELECT count(*) INTO v_n FROM net._http_response;
  IF v_n <> 1 THEN
    RAISE EXCEPTION 'expected one worker call, got %', v_n;
  END IF;
  SELECT url, headers INTO v_url, v_headers FROM net._http_response ORDER BY id DESC LIMIT 1;
  IF v_url <> 'https://backend.example/v1/internal/report-jobs/build' THEN
    RAISE EXCEPTION 'unexpected worker URL %', v_url;
  END IF;
  IF (v_headers ->> 'X-Report-Worker-Token') <> repeat('b', 64) THEN
    RAISE EXCEPTION 'worker token header missing';
  END IF;
  IF (v_headers ->> 'Content-Type') <> 'application/json' THEN
    RAISE EXCEPTION 'content type header missing';
  END IF;
  RAISE NOTICE 'OK: called % with the Vault worker token', v_url;
END $$;

\echo ''
\echo '--- 3. missing/short token and invalid URL fail closed ---'
UPDATE vault.decrypted_secrets SET decrypted_secret = NULL WHERE name = 'report_worker_token';
SELECT private.tick_report_jobs() AS missing_token_tick;
UPDATE vault.decrypted_secrets SET decrypted_secret = 'short' WHERE name = 'report_worker_token';
SELECT private.tick_report_jobs() AS short_token_tick;
UPDATE vault.decrypted_secrets SET decrypted_secret = repeat('b', 64) WHERE name = 'report_worker_token';
UPDATE vault.decrypted_secrets SET decrypted_secret = 'http://backend.example' WHERE name = 'report_worker_url';
SELECT private.tick_report_jobs() AS insecure_url_tick;
UPDATE vault.decrypted_secrets SET decrypted_secret = 'https://backend.example/path?token=leak' WHERE name = 'report_worker_url';
SELECT private.tick_report_jobs() AS path_url_tick;
DO $$
DECLARE v_n int;
BEGIN
  SELECT count(*) INTO v_n FROM net._http_response;
  IF v_n <> 1 THEN
    RAISE EXCEPTION 'misconfigured report scheduler made extra HTTP calls: %', v_n;
  END IF;
  RAISE NOTICE 'OK: invalid report scheduler configuration made no HTTP call';
END $$;

ROLLBACK;

\echo ''
\echo 'PASS: report expiry gate, Vault URL/token, headers, and fail-closed configuration.'
