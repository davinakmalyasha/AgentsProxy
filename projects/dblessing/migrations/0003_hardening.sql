-- 0003_hardening.sql — M7 hardening: receipt snapshot column, hot-path
-- indexes, and small defense-in-depth constraints/grants.
--
-- paid_after_idr snapshots the invoice paid total immediately after
-- this payment was confirmed, so a re-downloaded receipt never
-- rewrites history when later payments are recorded or voided
-- (voiding THIS payment still flips the receipt to 409). Writers set
-- it under the invoice row lock at confirmation time; the receipt
-- endpoint falls back to a cumulative computation for legacy NULLs.

ALTER TABLE dblessing_payments
  ADD COLUMN paid_after_idr bigint
  CHECK (paid_after_idr IS NULL OR paid_after_idr >= 0);

UPDATE dblessing_payments p
SET paid_after_idr = sub.cum
FROM (
  SELECT id,
         SUM(amount_idr) OVER (
           PARTITION BY invoice_id
           ORDER BY confirmed_at NULLS LAST, created_at, id
           ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS cum
    FROM dblessing_payments
   WHERE status = 'confirmed'
) sub
WHERE p.id = sub.id;

-- Staff pending-queue + status-filtered lists (payments list, agent
-- list_pending_claims): (tenant, status, created_at) seek + order.
CREATE INDEX dblessing_payments_tenant_status_created_idx
  ON dblessing_payments (tenant_id, status, created_at DESC, id DESC);

-- Reminder ledger list orders by created_at; the old
-- (tenant_id, status, updated_at) index never matched an ORDER BY.
-- Kept (additive-only law): dropping it needs a phased exception —
-- it costs one small index until then.
CREATE INDEX dblessing_reminder_sends_tenant_status_created_idx
  ON dblessing_reminder_sends (tenant_id, status, created_at DESC, id DESC);

-- Unpaid-invoice scans shared by the invoices list derived statuses,
-- the reminder candidate set, and agent list_tenants_due.
CREATE INDEX dblessing_invoices_unpaid_due_idx
  ON dblessing_invoices (tenant_id, due_date, id)
  WHERE status = 'issued' AND paid_idr < total_idr;

-- tenant_records is dormant for dblessing (all features own real
-- tables; the records handler soft-deletes). Uniform with the
-- dblessing_* tables: no DELETE grant for the runtime role.
REVOKE DELETE ON tenant_records FROM app_runtime;

-- Defense-in-depth checks (app layer already validates; these keep
-- future writers honest). difference_idr may legitimately be
-- negative (counted short), so it is intentionally unchecked.
ALTER TABLE dblessing_daily_closings
  ADD CONSTRAINT dblessing_closings_counted_nonneg CHECK (counted_cash_idr >= 0),
  ADD CONSTRAINT dblessing_closings_expected_nonneg CHECK (expected_cash_idr >= 0);

ALTER TABLE dblessing_room_types
  ADD CONSTRAINT dblessing_room_types_size_nonneg CHECK (size_m2 IS NULL OR size_m2 >= 0);
