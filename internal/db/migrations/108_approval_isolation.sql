-- 108_approval_isolation.sql — separate agent capabilities from human admin.
--
-- app_runtime may create and consume approvals for its own agent turn, but the
-- cross-tenant list/decide definers belong exclusively to platform_admin. The
-- HTTP handlers use the platform pool and pass the tenant from the live owner
-- session; the agent pool cannot approve its own work.
--
-- A partial unique index makes duplicate active approvals impossible under
-- concurrency. Creation returns the existing active capability instead of
-- minting another row for the same tenant/user/session/tool/argument hash.

-- Expired rows must not occupy the active-approval uniqueness set.
UPDATE public.agent_tool_approvals
   SET status = 'expired'
 WHERE status IN ('pending', 'approved')
   AND expires_at <= pg_catalog.now();

-- Repair duplicates from 103. Prefer an already-approved row so a human's
-- decision is retained; otherwise retain the oldest deterministic row.
WITH ranked AS (
  SELECT a.id,
         pg_catalog.row_number() OVER (
           PARTITION BY a.tenant_id, a.user_id, a.session_id,
                        a.tool_name, a.args_hash
           ORDER BY CASE WHEN a.status = 'approved' THEN 0 ELSE 1 END,
                    a.created_at, a.id
         ) AS rn
    FROM public.agent_tool_approvals a
   WHERE a.status IN ('pending', 'approved')
), retired AS (
  UPDATE public.agent_tool_approvals a
     SET status = 'expired'
    FROM ranked r
   WHERE a.id = r.id AND r.rn > 1
  RETURNING a.id
)
SELECT count(*) FROM retired;

CREATE UNIQUE INDEX IF NOT EXISTS agent_tool_approvals_active_unique
  ON public.agent_tool_approvals
       (tenant_id, user_id, session_id, tool_name, args_hash)
  WHERE status IN ('pending', 'approved');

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
  ON CONFLICT DO NOTHING
  RETURNING id INTO v_id;

  IF v_id IS NULL THEN
    -- A concurrent creator won the unique-index race. Read its committed row
    -- and return the same capability rather than leaking a unique violation.
    SELECT a.id INTO v_id
      FROM public.agent_tool_approvals a
     WHERE a.tenant_id = p_tenant
       AND a.user_id = p_user
       AND a.session_id = p_session
       AND a.tool_name = p_tool
       AND a.args_hash = p_hash
       AND a.status IN ('pending', 'approved')
       AND a.expires_at > pg_catalog.now()
     ORDER BY a.created_at, a.id
     LIMIT 1
     FOR UPDATE;
  END IF;

  IF v_id IS NULL THEN
    RAISE EXCEPTION 'active approval could not be created or recovered';
  END IF;
  RETURN v_id;
END;
$function$;

ALTER FUNCTION private.agent_approval_create(text, text, text, text, jsonb, text, interval)
  OWNER TO approval_owner;

REVOKE ALL ON FUNCTION
  private.agent_approval_create(text, text, text, text, jsonb, text, interval),
  private.agent_approval_consume(uuid, text, text, text, text, text),
  private.agent_approval_list(text),
  private.agent_approval_decide(uuid, text, text, text)
FROM PUBLIC;

-- Agent execution keeps only create/consume. List/decide are human admin
-- operations and must be unreachable from the tenant/business credential.
REVOKE ALL ON FUNCTION
  private.agent_approval_list(text),
  private.agent_approval_decide(uuid, text, text, text)
FROM app_runtime;

GRANT EXECUTE ON FUNCTION
  private.agent_approval_create(text, text, text, text, jsonb, text, interval),
  private.agent_approval_consume(uuid, text, text, text, text, text)
TO app_runtime;

GRANT EXECUTE ON FUNCTION
  private.agent_approval_list(text),
  private.agent_approval_decide(uuid, text, text, text)
TO platform_admin;

COMMENT ON INDEX public.agent_tool_approvals_active_unique IS
  'At most one pending/approved capability per tenant, user, ADK session, tool, and exact business-argument hash.';
