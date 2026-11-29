-- 106_quota_reservations.sql — durable, request-scoped quota reservations.
--
-- Redis is a rebuildable monthly snapshot, never the admission ledger. Every
-- quota-enforcing provider call first commits a reservation here. Admission,
-- release, and finalization serialize on (client_id, billing_month), then read
-- committed usage plus active estimates from PostgreSQL. Finalization inserts
-- the usage row and closes the same reservation in one transaction.

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'quota_owner') THEN
    CREATE ROLE quota_owner NOLOGIN;
  END IF;
  ALTER ROLE quota_owner NOLOGIN NOSUPERUSER BYPASSRLS NOCREATEROLE
    NOCREATEDB NOREPLICATION;
END $$;

GRANT quota_owner TO postgres;
GRANT USAGE ON SCHEMA public, private TO quota_owner;
GRANT USAGE, CREATE ON SCHEMA private TO quota_owner;

CREATE TABLE IF NOT EXISTS public.quota_reservations (
  request_id      uuid NOT NULL,
  client_id       uuid NOT NULL REFERENCES public.clients(id) ON DELETE CASCADE,
  billing_month   date NOT NULL,
  quota_limit     integer NOT NULL CHECK (quota_limit > 0),
  estimated_tokens bigint NOT NULL CHECK (estimated_tokens > 0),
  status          text NOT NULL DEFAULT 'active'
                  CHECK (status IN ('active', 'committed', 'released')),
  actual_tokens   bigint,
  -- Retention may delete old usage rows; SET NULL preserves the reservation's
  -- actual-token audit record without blocking the existing usage purge.
  usage_id        bigint REFERENCES public.usage(id) ON DELETE SET NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  finalized_at    timestamptz,
  PRIMARY KEY (request_id, billing_month),
  CONSTRAINT quota_reservations_month_start
    CHECK (billing_month = date_trunc('month', billing_month::timestamp)::date),
  CONSTRAINT quota_reservations_terminal_shape CHECK (
    (status = 'active' AND actual_tokens IS NULL AND usage_id IS NULL
      AND finalized_at IS NULL)
    OR
    (status = 'released' AND actual_tokens IS NULL AND usage_id IS NULL
      AND finalized_at IS NOT NULL)
    OR
    (status = 'committed' AND actual_tokens IS NOT NULL AND actual_tokens >= 0
      AND finalized_at IS NOT NULL)
  )
);

CREATE UNIQUE INDEX IF NOT EXISTS quota_reservations_usage_id_idx
  ON public.quota_reservations (usage_id)
  WHERE usage_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS quota_reservations_active_month_idx
  ON public.quota_reservations (client_id, billing_month)
  WHERE status = 'active';
CREATE INDEX IF NOT EXISTS quota_reservations_created_idx
  ON public.quota_reservations (created_at);

ALTER TABLE public.quota_reservations ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.quota_reservations FORCE ROW LEVEL SECURITY;
REVOKE ALL ON public.quota_reservations FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE ON public.quota_reservations TO quota_owner;
-- id is needed only for INSERT ... RETURNING when linking the finalized row.
GRANT SELECT (id, client_id, tokens_in, tokens_out, created_at), INSERT
  ON public.usage TO quota_owner;
GRANT USAGE, SELECT ON SEQUENCE public.usage_id_seq TO quota_owner;

-- All three lifecycle operations use this exact transaction-scoped lock. The
-- non-reserved compatibility writer uses it too, so a legacy usage append can
-- never slip between the aggregate read and a new reservation commit.
CREATE OR REPLACE FUNCTION private.quota_reservation_lock(p_client uuid, p_month date)
RETURNS void
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = ''
AS $function$
BEGIN
  IF p_month IS NULL OR
     p_month <> pg_catalog.date_trunc('month', p_month::timestamp)::date THEN
    RAISE EXCEPTION 'billing month must be the first day of a UTC month';
  END IF;
  PERFORM pg_catalog.pg_advisory_xact_lock(
    pg_catalog.hashtextextended(p_client::text || ':' || p_month::text, 0));
END;
$function$;

-- Authoritative monthly aggregate. Usage is attributed to the reservation's
-- UTC billing month, not the wall-clock month in which finalization happened.
CREATE OR REPLACE FUNCTION private.quota_month_usage(p_client uuid, p_month date)
RETURNS bigint
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $function$
  SELECT
    (SELECT COALESCE(SUM(u.tokens_in::bigint + u.tokens_out::bigint), 0)::bigint
       FROM public.usage u
      WHERE u.client_id = p_client
        AND u.created_at >= p_month::timestamp AT TIME ZONE 'UTC'
        AND u.created_at < ((p_month + INTERVAL '1 month')::timestamp
                            AT TIME ZONE 'UTC'))
    +
    (SELECT COALESCE(SUM(r.estimated_tokens), 0)::bigint
       FROM public.quota_reservations r
      WHERE r.client_id = p_client
        AND r.billing_month = p_month
        AND r.status = 'active');
$function$;

-- Returns (outcome, used). An existing active request is idempotent; a reused
-- UUID for an already finalized/released request must not dispatch again.
CREATE OR REPLACE FUNCTION private.reserve_quota(
  p_request uuid,
  p_client uuid,
  p_month date,
  p_limit integer,
  p_estimate bigint
)
RETURNS TABLE(outcome text, used bigint)
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v public.quota_reservations%ROWTYPE;
  v_used bigint;
BEGIN
  PERFORM private.quota_reservation_lock(p_client, p_month);

  SELECT * INTO v
    FROM public.quota_reservations r
   WHERE r.request_id = p_request AND r.billing_month = p_month
   FOR UPDATE;

  IF FOUND THEN
    IF v.client_id <> p_client THEN
      RETURN QUERY SELECT 'scope_mismatch'::text,
        private.quota_month_usage(p_client, p_month);
      RETURN;
    END IF;
    IF v.quota_limit <> p_limit OR v.estimated_tokens <> p_estimate THEN
      RETURN QUERY SELECT 'conflict'::text,
        private.quota_month_usage(p_client, p_month);
      RETURN;
    END IF;
    RETURN QUERY SELECT
      CASE v.status
        WHEN 'active' THEN 'reserved_existing'::text
        WHEN 'committed' THEN 'committed'::text
        ELSE 'released'::text
      END,
      private.quota_month_usage(p_client, p_month);
    RETURN;
  END IF;

  v_used := private.quota_month_usage(p_client, p_month);
  IF v_used + p_estimate > p_limit THEN
    RETURN QUERY SELECT 'exceeded'::text, v_used;
    RETURN;
  END IF;

  INSERT INTO public.quota_reservations
         (request_id, client_id, billing_month, quota_limit, estimated_tokens)
  VALUES (p_request, p_client, p_month, p_limit, p_estimate);

  RETURN QUERY SELECT 'reserved'::text, v_used + p_estimate;
END;
$function$;

-- Release is only for a call known not to have reached/spent at the provider.
-- Interrupted or unknown calls deliberately remain active and conservative.
CREATE OR REPLACE FUNCTION private.release_quota(
  p_request uuid,
  p_client uuid,
  p_month date
)
RETURNS TABLE(outcome text, used bigint)
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v public.quota_reservations%ROWTYPE;
BEGIN
  PERFORM private.quota_reservation_lock(p_client, p_month);

  SELECT * INTO v
    FROM public.quota_reservations r
   WHERE r.request_id = p_request AND r.billing_month = p_month
   FOR UPDATE;

  IF NOT FOUND THEN
    RETURN QUERY SELECT 'not_found'::text,
      private.quota_month_usage(p_client, p_month);
    RETURN;
  END IF;
  IF v.client_id <> p_client THEN
    RETURN QUERY SELECT 'scope_mismatch'::text,
      private.quota_month_usage(p_client, p_month);
    RETURN;
  END IF;
  IF v.status = 'committed' THEN
    RETURN QUERY SELECT 'committed'::text,
      private.quota_month_usage(p_client, p_month);
    RETURN;
  END IF;
  IF v.status = 'active' THEN
    UPDATE public.quota_reservations r
       SET status = 'released', finalized_at = pg_catalog.now()
     WHERE r.request_id = p_request AND r.billing_month = p_month;
  END IF;

  RETURN QUERY SELECT 'released'::text,
    private.quota_month_usage(p_client, p_month);
END;
$function$;

-- The usage INSERT and active->committed transition are one statement/transaction.
-- Retrying an identical finalization is idempotent; conflicting actuals, another
-- client, another month, or a released reservation can never close this request.
CREATE OR REPLACE FUNCTION private.commit_quota(
  p_request uuid,
  p_client uuid,
  p_month date,
  p_tokens_in integer,
  p_tokens_out integer,
  p_cost double precision,
  p_model text,
  p_kind text
)
RETURNS TABLE(outcome text, used bigint)
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v public.quota_reservations%ROWTYPE;
  v_usage_id bigint;
  v_actual bigint := p_tokens_in::bigint + p_tokens_out::bigint;
BEGIN
  PERFORM private.quota_reservation_lock(p_client, p_month);

  SELECT * INTO v
    FROM public.quota_reservations r
   WHERE r.request_id = p_request AND r.billing_month = p_month
   FOR UPDATE;

  IF NOT FOUND THEN
    RETURN QUERY SELECT 'not_found'::text,
      private.quota_month_usage(p_client, p_month);
    RETURN;
  END IF;
  IF v.client_id <> p_client THEN
    RETURN QUERY SELECT 'scope_mismatch'::text,
      private.quota_month_usage(p_client, p_month);
    RETURN;
  END IF;
  IF v.status = 'released' THEN
    RETURN QUERY SELECT 'released'::text,
      private.quota_month_usage(p_client, p_month);
    RETURN;
  END IF;
  IF v.status = 'committed' THEN
    IF v.actual_tokens <> v_actual THEN
      RETURN QUERY SELECT 'conflict'::text,
        private.quota_month_usage(p_client, p_month);
      RETURN;
    END IF;
    RETURN QUERY SELECT 'committed'::text,
      private.quota_month_usage(p_client, p_month);
    RETURN;
  END IF;

  INSERT INTO public.usage
         (client_id, tokens_in, tokens_out, cost_usd, model, kind, created_at)
  VALUES (p_client, p_tokens_in, p_tokens_out,
          p_cost::numeric(10,6), p_model, p_kind,
          p_month::timestamp AT TIME ZONE 'UTC')
  RETURNING id INTO v_usage_id;

  UPDATE public.quota_reservations r
     SET status = 'committed',
         actual_tokens = v_actual,
         usage_id = v_usage_id,
         finalized_at = pg_catalog.now()
   WHERE r.request_id = p_request AND r.billing_month = p_month;

  RETURN QUERY SELECT 'committed'::text,
    private.quota_month_usage(p_client, p_month);
END;
$function$;

-- Preserve private.record_usage for non-reserved feature callers, but make its
-- append participate in the same client/month serialization as admission.
CREATE OR REPLACE FUNCTION private.record_usage(
  p_client     uuid,
  p_tokens_in  integer,
  p_tokens_out integer,
  p_cost       double precision,
  p_model      text,
  p_kind       text
)
RETURNS void
LANGUAGE sql
VOLATILE
SECURITY DEFINER
SET search_path = ''
AS $function$
  SELECT pg_catalog.pg_advisory_xact_lock(
    pg_catalog.hashtextextended(
      p_client::text || ':' ||
      pg_catalog.date_trunc('month', (pg_catalog.now() AT TIME ZONE 'UTC'))::date::text,
      0));

  INSERT INTO public.usage
         (client_id, tokens_in, tokens_out, cost_usd, model, kind)
  VALUES (p_client, p_tokens_in, p_tokens_out,
          p_cost::numeric(10,6), p_model, p_kind);
$function$;

ALTER FUNCTION private.quota_reservation_lock(uuid, date) OWNER TO quota_owner;
ALTER FUNCTION private.quota_month_usage(uuid, date) OWNER TO quota_owner;
ALTER FUNCTION private.reserve_quota(uuid, uuid, date, integer, bigint)
  OWNER TO quota_owner;
ALTER FUNCTION private.release_quota(uuid, uuid, date) OWNER TO quota_owner;
ALTER FUNCTION private.commit_quota(uuid, uuid, date, integer, integer,
                                     double precision, text, text)
  OWNER TO quota_owner;

REVOKE ALL ON FUNCTION private.quota_reservation_lock(uuid, date) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.quota_month_usage(uuid, date) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.reserve_quota(uuid, uuid, date, integer, bigint)
  FROM PUBLIC;
REVOKE ALL ON FUNCTION private.release_quota(uuid, uuid, date) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.commit_quota(uuid, uuid, date, integer, integer,
                                            double precision, text, text)
  FROM PUBLIC;

GRANT EXECUTE ON FUNCTION
  private.quota_month_usage(uuid, date),
  private.reserve_quota(uuid, uuid, date, integer, bigint),
  private.release_quota(uuid, uuid, date),
  private.commit_quota(uuid, uuid, date, integer, integer, double precision, text, text)
  TO app_runtime;

COMMENT ON TABLE public.quota_reservations IS
  'Durable provider-call estimates keyed by request UUID and UTC billing month. Active rows conservatively retain interrupted or unknown spend.';
COMMENT ON FUNCTION private.quota_month_usage(uuid, date) IS
  'Authoritative committed usage plus active reservations for one client and UTC month.';
