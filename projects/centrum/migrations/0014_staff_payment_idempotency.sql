-- 0014_staff_payment_idempotency.sql — one staff-payment ledger row per
-- approved agent action. The approval UUID is the stable idempotency key;
-- a retry after a lost tool response cannot record payroll twice.

ALTER TABLE project_centrum.sports_staff_payments
  ADD COLUMN IF NOT EXISTS idempotency_key text;

CREATE UNIQUE INDEX IF NOT EXISTS sports_staff_payments_tenant_idem_uniq
  ON project_centrum.sports_staff_payments (tenant_id, idempotency_key)
  WHERE idempotency_key IS NOT NULL;

COMMENT ON COLUMN project_centrum.sports_staff_payments.idempotency_key IS
  'Agent tool approval UUID; null for manual HTTP writes.';
