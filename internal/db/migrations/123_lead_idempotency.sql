-- 123_lead_idempotency.sql — idempotency for public lead intake
-- (POST /leads, migration 068 leads table).
--
-- idempotency_key_hash is the SHA-256 of the caller's Idempotency-Key
-- (never the raw key), or NULL for legacy no-key submissions. The partial
-- unique index makes one key one lead; payload_hash fingerprints the
-- trimmed name/whatsapp/business/message so a key reused with a different
-- payload is a conflict, not a silent second lead (same discipline as
-- orders.idempotency_key and mcp_email_sends, migration 122). Additive only.

ALTER TABLE leads ADD COLUMN IF NOT EXISTS idempotency_key_hash TEXT;
ALTER TABLE leads ADD COLUMN IF NOT EXISTS payload_hash TEXT;

CREATE UNIQUE INDEX IF NOT EXISTS idx_leads_idempotency_key_hash
  ON leads (idempotency_key_hash) WHERE idempotency_key_hash IS NOT NULL;

GRANT SELECT, INSERT, UPDATE, DELETE ON leads TO agency_runtime;
GRANT USAGE, SELECT ON leads_id_seq TO agency_runtime;
