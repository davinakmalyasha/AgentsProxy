-- 0005_perf_indexes.sql — additive indexes for real query patterns.
--
-- Audited list queries that previously had to sort/filter without a
-- matching index once tables grow (payments history, unfiltered
-- notifications, reminder ledger, leads, user/tenant directories,
-- room-type usage, invoices by due date, camera checks, lease history,
-- open-move guard, and the WIB confirmed-cash sum for closings).
-- Additive only: no existing index is dropped or rewritten.

CREATE INDEX IF NOT EXISTS dblessing_payments_tenant_created_idx
  ON dblessing_payments (tenant_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS dblessing_payments_confirmed_cash_idx
  ON dblessing_payments (tenant_id, confirmed_at)
  WHERE status = 'confirmed' AND method = 'cash';

CREATE INDEX IF NOT EXISTS dblessing_notifications_inbox_created_idx
  ON dblessing_notifications (tenant_id, user_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS dblessing_reminder_sends_tenant_created_idx
  ON dblessing_reminder_sends (tenant_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS dblessing_leads_tenant_created_idx
  ON dblessing_leads (tenant_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS dblessing_users_tenant_role_name_idx
  ON dblessing_users (tenant_id, role, full_name, email, id);

CREATE INDEX IF NOT EXISTS dblessing_users_tenant_name_idx
  ON dblessing_users (tenant_id, full_name, email, id);

CREATE INDEX IF NOT EXISTS dblessing_rooms_live_type_idx
  ON dblessing_rooms (tenant_id, room_type_id)
  WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS dblessing_invoices_tenant_due_created_idx
  ON dblessing_invoices (tenant_id, due_date, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS dblessing_camera_checks_tenant_camera_idx
  ON dblessing_camera_checks (tenant_id, camera_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS dblessing_moves_lease_status_idx
  ON dblessing_moves (tenant_id, from_lease_id, status);

CREATE INDEX IF NOT EXISTS dblessing_leases_tenant_user_idx
  ON dblessing_leases (tenant_id, user_id, start_date DESC);

CREATE INDEX IF NOT EXISTS dblessing_leases_tenant_room_idx
  ON dblessing_leases (tenant_id, room_id, start_date DESC);
