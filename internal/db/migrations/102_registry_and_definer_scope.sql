-- 102_registry_and_definer_scope.sql — expand the tenant-registry boundary.
--
-- app_runtime used to hold SELECT on public.clients so every request could
-- resolve a token or tenant slug. That put the whole registry — names,
-- token verifiers, quotas, feature sets and schemas — behind the same
-- credential that runs tenant SQL. A single injection could enumerate or
-- modify every tenant's routing row.
--
-- The four lookups the runtime actually needs are now definers owned by
-- registry_reader (NOLOGIN BYPASSRLS, SELECT on clients only). They return
-- the routing/serving columns and never token_hash. platform_admin keeps
-- direct registry access for provisioning and boot audits.
--
-- This is the additive/expand half. The old binary still reads clients
-- directly, so the policy and SELECT grant remain until the post-deploy
-- contract migration (111) runs after every old instance is drained.

GRANT SELECT ON public.clients TO registry_reader;

DROP POLICY IF EXISTS clients_registry_reader ON public.clients;
CREATE POLICY clients_registry_reader ON public.clients
  FOR SELECT TO registry_reader USING (true);

CREATE OR REPLACE FUNCTION private.client_by_token(p_hash text)
RETURNS TABLE(id uuid, tenant_id text, name text, status text,
              monthly_quota_tokens integer, vertical text,
              features text[], db_schema text)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $function$
  SELECT c.id, c.tenant_id, c.name, c.status, c.monthly_quota_tokens,
         c.vertical, c.features, c.db_schema
    FROM public.clients c
   WHERE c.token_hash = p_hash;
$function$;

CREATE OR REPLACE FUNCTION private.tenant_lookup(p_tenant text)
RETURNS TABLE(id uuid, tenant_id text, name text, status text,
              monthly_quota_tokens integer, vertical text,
              features text[], db_schema text)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $function$
  SELECT c.id, c.tenant_id, c.name, c.status, c.monthly_quota_tokens,
         c.vertical, c.features, c.db_schema
    FROM public.clients c
   WHERE c.tenant_id = p_tenant;
$function$;

CREATE OR REPLACE FUNCTION private.tenant_status(p_tenant text)
RETURNS text
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $function$
  SELECT COALESCE((SELECT c.status FROM public.clients c
                    WHERE c.tenant_id = p_tenant), '');
$function$;

-- Boot/admin audit only. Never granted to app_runtime: this is the whole
-- registry, including paused tenants, and belongs to the provisioning
-- plane.
CREATE OR REPLACE FUNCTION private.tenant_registry()
RETURNS TABLE(tenant_id text, db_schema text, vertical text,
              features text[], status text)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $function$
  SELECT c.tenant_id, c.db_schema, c.vertical, c.features, c.status
    FROM public.clients c
   ORDER BY c.tenant_id;
$function$;

ALTER FUNCTION private.client_by_token(text) OWNER TO registry_reader;
ALTER FUNCTION private.tenant_lookup(text) OWNER TO registry_reader;
ALTER FUNCTION private.tenant_status(text) OWNER TO registry_reader;
ALTER FUNCTION private.tenant_registry() OWNER TO registry_reader;

REVOKE ALL ON FUNCTION private.client_by_token(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.tenant_lookup(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.tenant_status(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION private.tenant_registry() FROM PUBLIC;

GRANT EXECUTE ON FUNCTION
  private.client_by_token(text),
  private.tenant_lookup(text),
  private.tenant_status(text)
TO app_runtime;

GRANT EXECUTE ON FUNCTION private.tenant_registry() TO platform_admin, schema_reader;

-- Keep the legacy policy/grant during the rolling compatibility window.
-- 111_registry_contract.sql removes them after the new binary is live.
COMMENT ON TABLE public.clients IS
  'Tenant registry. New binaries resolve through private.client_by_token/tenant_lookup; direct app_runtime access is removed by contract migration 111.';
