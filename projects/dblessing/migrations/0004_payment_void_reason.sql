-- 0004_payment_void_reason.sql — persist the void reason on the
-- payment row itself (mirrors declined_reason), so payment history
-- and exports carry WHY a confirmed payment was reversed without
-- digging through the audit trail. The void path already requires
-- a non-empty reason (owner + step-up); writers set it under the
-- payment row lock in the same UPDATE that flips the status.

ALTER TABLE dblessing_payments
  ADD COLUMN void_reason text NOT NULL DEFAULT '';
