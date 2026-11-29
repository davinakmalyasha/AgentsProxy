-- 111_registry_contract.sql — finish the tenant-registry isolation cutover.
--
-- Migration 102 created the narrow registry definers while retaining the
-- legacy app_runtime SELECT grant/policy so the old binary could keep serving
-- during the rolling deploy. Run this contract migration only after the new
-- binary is live and every old instance has been drained.

DROP POLICY IF EXISTS clients_read_runtime ON public.clients;
REVOKE SELECT ON public.clients FROM app_runtime;

-- Staff session mutation/resolution belongs to auth_runtime. Keeping these
-- grants on the tenant SQL credential would let a SQL-injection primitive mint
-- a session for any user UUID or resolve a stolen token hash.
REVOKE EXECUTE ON FUNCTION
  private.staff_session_create(text, uuid, text, timestamptz),
  private.staff_session_resolve(text),
  private.staff_session_resolve_v2(text),
  private.delete_session(text)
FROM app_runtime;

COMMENT ON TABLE public.clients IS
  'Tenant registry. app_runtime resolves it only through private.client_by_token/tenant_lookup; platform_admin owns provisioning.';
