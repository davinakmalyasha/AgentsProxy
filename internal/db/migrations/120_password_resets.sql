-- 120_password_resets.sql — emailed password-reset tokens for the agency plane.
--
-- A token is 256-bit random, emailed in plaintext to the account owner and
-- stored only as its SHA-256 hash (same discipline as login_otps and
-- signup_requests). Single use, 30-minute life. Requesting a new token
-- invalidates older unused ones for the same user. Additive only.

CREATE TABLE IF NOT EXISTS password_resets (
  id          BIGSERIAL PRIMARY KEY,
  user_id     BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  token_hash  TEXT NOT NULL,
  expires_at  TIMESTAMPTZ NOT NULL,
  used_at     TIMESTAMPTZ,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS password_resets_user_idx ON password_resets (user_id);
CREATE INDEX IF NOT EXISTS password_resets_token_idx ON password_resets (token_hash);

GRANT SELECT, INSERT, UPDATE, DELETE ON password_resets TO agency_runtime;
GRANT USAGE, SELECT ON password_resets_id_seq TO agency_runtime;
