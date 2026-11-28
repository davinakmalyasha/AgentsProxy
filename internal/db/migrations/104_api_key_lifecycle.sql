-- 104_api_key_lifecycle.sql — API keys expire, rotate, revoke with a
-- reason, and can be restricted to source CIDRs.
--
-- Existing keys receive a 90-day life. Legacy wildcard scopes are narrowed
-- to the only scope the current machine routes require ("agent"); the auth
-- middleware no longer honours "*".

ALTER TABLE public.api_keys
  ADD COLUMN IF NOT EXISTS expires_at timestamptz,
  ADD COLUMN IF NOT EXISTS last_used_ip text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS revoked_reason text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS rotated_from uuid,
  ADD COLUMN IF NOT EXISTS allowed_cidrs text[] NOT NULL DEFAULT '{}'::text[];

UPDATE public.api_keys
   SET expires_at = now() + interval '90 days'
 WHERE expires_at IS NULL;

ALTER TABLE public.api_keys
  ALTER COLUMN expires_at SET DEFAULT now() + interval '90 days',
  ALTER COLUMN expires_at SET NOT NULL;

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
     WHERE conname = 'api_keys_rotated_from_fk'
       AND conrelid = 'public.api_keys'::regclass
  ) THEN
    ALTER TABLE public.api_keys
      ADD CONSTRAINT api_keys_rotated_from_fk
      FOREIGN KEY (rotated_from) REFERENCES public.api_keys(id) ON DELETE SET NULL;
  END IF;
END $$;

UPDATE public.api_keys
   SET scopes = ARRAY['agent']::text[]
 WHERE scopes @> ARRAY['*']::text[];

CREATE INDEX IF NOT EXISTS api_keys_expiry_idx
  ON public.api_keys (expires_at) WHERE revoked_at IS NULL;

COMMENT ON COLUMN public.api_keys.expires_at IS
  'Hard expiry. APIKeyAuth rejects the key at or after this timestamp.';
COMMENT ON COLUMN public.api_keys.allowed_cidrs IS
  'Optional source CIDR allowlist. Empty means any source; malformed entries fail closed.';
COMMENT ON COLUMN public.api_keys.rotated_from IS
  'Previous key revoked by the rotation that created this key.';
