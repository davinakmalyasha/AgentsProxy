-- 124_staff_session_auth_method.sql — record HOW a session was proven,
-- so step-up ("recent authentication") can distinguish a fresh password
-- or MFA-verified session from a Google-direct session.
--
-- Expand-only: new column defaults to 'password' for rows minted before
-- this migration (they were all password/MFA era sessions), a new
-- definer creates sessions with an explicit method, and
-- staff_session_recent now additionally requires the method to be
-- step-up eligible. Google-direct sessions (method='google') remain
-- fully valid authenticated sessions — they simply do not satisfy
-- recent-auth step-up until the user re-proves with password or MFA.

ALTER TABLE public.staff_sessions
  ADD COLUMN IF NOT EXISTS auth_method text NOT NULL DEFAULT 'password'
    CHECK (auth_method IN ('password', 'mfa', 'google'));

CREATE OR REPLACE FUNCTION private.staff_session_create_m(
  p_tenant     text,
  p_user_id    uuid,
  p_token_hash text,
  p_expires_at timestamp with time zone,
  p_method     text
) RETURNS uuid
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $function$
DECLARE
  v_id uuid;
BEGIN
  IF p_method NOT IN ('password', 'mfa', 'google') THEN
    RAISE EXCEPTION 'invalid auth method: %', p_method;
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM public.clients
     WHERE tenant_id = p_tenant AND status = 'active'
  ) THEN
    RETURN NULL;
  END IF;

  INSERT INTO public.staff_sessions (user_id, token_hash, expires_at, tenant_id, auth_method)
  VALUES (p_user_id, p_token_hash, p_expires_at, p_tenant, p_method)
  ON CONFLICT (token_hash) DO UPDATE
    SET expires_at   = EXCLUDED.expires_at,
        tenant_id    = EXCLUDED.tenant_id,
        auth_method  = EXCLUDED.auth_method,
        created_at   = pg_catalog.now(),
        last_seen_at = pg_catalog.now()
  RETURNING id INTO v_id;
  RETURN v_id;
END;
$function$;

ALTER FUNCTION private.staff_session_create_m(text, uuid, text, timestamp with time zone, text) OWNER TO auth_definer;
REVOKE ALL ON FUNCTION private.staff_session_create_m(text, uuid, text, timestamp with time zone, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION private.staff_session_create_m(text, uuid, text, timestamp with time zone, text) TO auth_runtime;

CREATE OR REPLACE FUNCTION private.staff_session_recent(
  p_token_hash text, p_max_age interval)
RETURNS boolean
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $function$
  SELECT COALESCE(
           p_max_age > interval '0'
           AND p_max_age <= interval '1 day'
           AND EXISTS (
             SELECT 1
               FROM public.staff_sessions s
              WHERE s.token_hash = p_token_hash
                AND s.expires_at > pg_catalog.now()
                AND s.created_at >= pg_catalog.now() - p_max_age
                AND s.auth_method IN ('password', 'mfa')
           ),
           false
         );
$function$;

ALTER FUNCTION private.staff_session_recent(text, interval) OWNER TO auth_definer;
REVOKE ALL ON FUNCTION private.staff_session_recent(text, interval) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION private.staff_session_recent(text, interval) TO auth_runtime;
