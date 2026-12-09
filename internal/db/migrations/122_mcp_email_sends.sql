-- 122_mcp_email_sends.sql — idempotency ledger + daily-cap counters for
-- email_send (MCP tool and REST POST /agent/email/send).
--
-- One row per (api_key_id, key_hash): key_hash is the SHA-256 of the
-- caller's idempotency key (never the raw key), or a random hash generated
-- server-side for legacy no-key sends so cap counting always has a row.
-- payload_hash fingerprints the normalized to/subject/html so a key reused
-- with a different payload is a conflict, not a silent second send.
--
-- api_key_id is TEXT, matching audit_logs.actor_id which stores api_keys.id
-- as text (api_keys.id is UUID; the actor carries it as id::text). This
-- keeps the ledger writable for any string form of a key id and identical
-- in convention to the audit rows written next to it.
--
-- Status lifecycle: pending (reserved under an advisory lock, sender will
-- deliver outside the reserving transaction) -> sent | failed. Failed and
-- stale-pending rows are reclaimable by a retry; sent rows are terminal
-- and are the rows the per-day cap counts. message_id stays NULL for now:
-- the agency Notifier returns only an error, so there is no provider
-- message id to store without changing that interface. Additive only.

CREATE TABLE IF NOT EXISTS mcp_email_sends (
  id           BIGSERIAL PRIMARY KEY,
  api_key_id   TEXT NOT NULL,
  key_hash     TEXT NOT NULL,
  payload_hash TEXT NOT NULL,
  recipient    TEXT NOT NULL,
  status       TEXT NOT NULL CHECK (status IN ('pending', 'sent', 'failed')),
  message_id   TEXT,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (api_key_id, key_hash)
);

CREATE INDEX IF NOT EXISTS idx_mcp_email_sends_api_key_created
  ON mcp_email_sends (api_key_id, created_at DESC);

GRANT SELECT, INSERT, UPDATE, DELETE ON mcp_email_sends TO agency_runtime;
GRANT USAGE, SELECT ON mcp_email_sends_id_seq TO agency_runtime;
