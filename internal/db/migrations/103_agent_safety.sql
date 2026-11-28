-- 103_agent_safety.sql — token metering support and a real approval
-- capability for mutating agent tools.
--
-- A model cannot approve its own tool call. The runtime creates a pending
-- row with the exact argument hash; an authenticated owner approves/denies it
-- through the API; the tool consumes the approved capability atomically and
-- only then executes. Approval IDs are single-use and expire after 5 minutes.
--
-- usage.kind gains "agent" so ADK turns can be metered separately from proxy
-- chat and feature business writes.

ALTER TABLE public.usage DROP CONSTRAINT IF EXISTS usage_kind_check;
ALTER TABLE public.usage
  ADD CONSTRAINT usage_kind_check CHECK (kind IN ('chat', 'business', 'agent'));

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'approval_owner') THEN
    CREATE ROLE approval_owner NOLOGIN;
  END IF;
  ALTER ROLE approval_owner NOLOGIN NOSUPERUSER BYPASSRLS NOCREATEROLE NOCREATEDB NOREPLICATION;
END $$;

GRANT approval_owner TO postgres;
GRANT USAGE ON SCHEMA public, private TO approval_owner;
GRANT USAGE, CREATE ON SCHEMA private TO approval_owner;

CREATE TABLE IF NOT EXISTS public.agent_tool_approvals (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id    text NOT NULL REFERENCES clients(tenant_id) ON DELETE CASCADE,
  user_id      text NOT NULL,
  session_id   text NOT NULL,
  tool_name    text NOT NULL,
  args_hash    text NOT NULL,
  args         jsonb NOT NULL,
  status       text NOT NULL DEFAULT 'pending'
               CHECK (status IN ('pending', 'approved', 'denied', 'consumed', 'expired')),
  expires_at   timestamptz NOT NULL,
  approved_by  text,
  approved_at  timestamptz,
  consumed_at  timestamptz,
  created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS agent_tool_approvals_pending_idx
  ON public.agent_tool_approvals (tenant_id, created_at)
  WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS agent_tool_approvals_expiry_idx
  ON public.agent_tool_approvals (expires_at)
  WHERE status IN ('pending', 'approved');

ALTER TABLE public.agent_tool_approvals ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.agent_tool_approvals FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS agent_tool_approvals_isolation ON public.agent_tool_approvals;
CREATE POLICY agent_tool_approvals_isolation ON public.agent_tool_approvals
  FOR ALL USING (tenant_id = current_setting('app.tenant_id', true))
  WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

REVOKE ALL ON public.agent_tool_approvals FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.agent_tool_approvals TO approval_owner;

CREATE OR REPLACE FUNCTION private.agent_approval_create(
  p_tenant text, p_user text, p_session text, p_tool text,
  p_args jsonb, p_hash text, p_ttl interval)
RETURNS uuid
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_id uuid;
BEGIN
  IF p_ttl <= interval '0' OR p_ttl > interval '1 hour' THEN
    RAISE EXCEPTION 'approval ttl must be between 0 and 1 hour';
  END IF;
  IF octet_length(p_hash) <> 64 OR p_hash !~ '^[0-9a-f]{64}$' THEN
    RAISE EXCEPTION 'invalid approval arguments hash';
  END IF;

  UPDATE public.agent_tool_approvals a
     SET status = 'expired'
   WHERE a.tenant_id = p_tenant
     AND a.user_id = p_user
     AND a.session_id = p_session
     AND a.tool_name = p_tool
     AND a.args_hash = p_hash
     AND a.status IN ('pending', 'approved')
     AND a.expires_at <= pg_catalog.now();

  INSERT INTO public.agent_tool_approvals
         (tenant_id, user_id, session_id, tool_name, args_hash, args, expires_at)
  VALUES (p_tenant, p_user, p_session, p_tool, p_hash, p_args,
          pg_catalog.now() + p_ttl)
  RETURNING id INTO v_id;
  RETURN v_id;
END;
$function$;

CREATE OR REPLACE FUNCTION private.agent_approval_consume(
  p_id uuid, p_tenant text, p_user text, p_session text,
  p_tool text, p_hash text)
RETURNS text
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v public.agent_tool_approvals%ROWTYPE;
BEGIN
  SELECT * INTO v
    FROM public.agent_tool_approvals a
   WHERE a.id = p_id
   FOR UPDATE;
  IF NOT FOUND THEN
    RETURN 'not_found';
  END IF;
  IF v.tenant_id <> p_tenant OR v.user_id <> p_user
     OR v.session_id <> p_session OR v.tool_name <> p_tool
     OR v.args_hash <> p_hash THEN
    RETURN 'mismatch';
  END IF;
  IF v.status IN ('denied', 'consumed', 'expired') THEN
    RETURN v.status;
  END IF;
  IF v.expires_at <= pg_catalog.now() THEN
    UPDATE public.agent_tool_approvals a
       SET status = 'expired'
     WHERE a.id = p_id;
    RETURN 'expired';
  END IF;
  IF v.status = 'pending' THEN
    RETURN 'pending';
  END IF;
  IF v.status = 'approved' THEN
    UPDATE public.agent_tool_approvals a
       SET status = 'consumed', consumed_at = pg_catalog.now()
     WHERE a.id = p_id;
    RETURN 'ok';
  END IF;
  RETURN v.status;
END;
$function$;

CREATE OR REPLACE FUNCTION private.agent_approval_list(p_tenant text)
RETURNS TABLE(id uuid, tool_name text, user_id text, session_id text,
              args jsonb, status text, expires_at timestamptz,
              created_at timestamptz)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $function$
  SELECT a.id, a.tool_name, a.user_id, a.session_id, a.args, a.status,
         a.expires_at, a.created_at
    FROM public.agent_tool_approvals a
   WHERE a.tenant_id = p_tenant
     AND a.status IN ('pending', 'approved')
     AND a.expires_at > pg_catalog.now()
   ORDER BY a.created_at
   LIMIT 200;
$function$;

CREATE OR REPLACE FUNCTION private.agent_approval_decide(
  p_id uuid, p_tenant text, p_decider text, p_decision text)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n integer;
BEGIN
  IF p_decision NOT IN ('approved', 'denied') THEN
    RETURN false;
  END IF;
  UPDATE public.agent_tool_approvals a
     SET status = p_decision,
         approved_by = p_decider,
         approved_at = pg_catalog.now()
   WHERE a.id = p_id
     AND a.tenant_id = p_tenant
     AND a.status = 'pending'
     AND a.expires_at > pg_catalog.now();
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n > 0;
END;
$function$;

ALTER FUNCTION private.agent_approval_create(text, text, text, text, jsonb, text, interval) OWNER TO approval_owner;
ALTER FUNCTION private.agent_approval_consume(uuid, text, text, text, text, text) OWNER TO approval_owner;
ALTER FUNCTION private.agent_approval_list(text) OWNER TO approval_owner;
ALTER FUNCTION private.agent_approval_decide(uuid, text, text, text) OWNER TO approval_owner;

REVOKE ALL ON FUNCTION private.agent_approval_create(text, text, text, text, jsonb, text, interval) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.agent_approval_consume(uuid, text, text, text, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.agent_approval_list(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.agent_approval_decide(uuid, text, text, text) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION
  private.agent_approval_create(text, text, text, text, jsonb, text, interval),
  private.agent_approval_consume(uuid, text, text, text, text, text),
  private.agent_approval_list(text),
  private.agent_approval_decide(uuid, text, text, text)
TO app_runtime;

CREATE OR REPLACE FUNCTION private.agent_approval_retention()
RETURNS bigint
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_n bigint;
BEGIN
  DELETE FROM public.agent_tool_approvals a
   WHERE a.created_at < pg_catalog.now() - interval '30 days';
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n;
END;
$function$;
ALTER FUNCTION private.agent_approval_retention() OWNER TO approval_owner;
REVOKE ALL ON FUNCTION private.agent_approval_retention() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION private.agent_approval_retention() TO platform_admin;

COMMENT ON TABLE public.agent_tool_approvals IS
  'Human approval capabilities for mutating agent tools. Single-use, argument-hash bound, five-minute default TTL.';
