-- reset-centrum.sql — wipe dummy/test data for the centrum tenant and
-- recreate exactly one owner + one pegawai staff account.
--
-- Run in the PRODUCTION Supabase SQL editor (postgres role), which
-- bypasses RLS. Before running: take a backup / note a PITR point
-- (Supabase dashboard -> Database -> Backups). The whole script is one
-- transaction: any error rolls everything back, nothing half-deletes.
--
-- BEFORE RUNNING, edit the two INSERT values at the bottom:
--   OWNER_EMAIL / OWNER_PASSWORD (8-72 chars) / OWNER_NAME
--   PEGAWAI_EMAIL / PEGAWAI_PASSWORD (8-72 chars) / PEGAWAI_NAME
-- Avoid single quotes in passwords (or double them: it''s).
--
-- Scope (default): all transactional centrum data + ALL existing staff
-- accounts (incl. the dummy owner) are deleted. Courts
-- (sports_facilities) and pricing rules (sports_pricing_rules) are KEPT
-- so the venue works immediately. To wipe those too, uncomment the
-- OPTIONAL section near the bottom.
--
-- Deliberately NOT touched: clients, frontend_origins (incl. the new
-- centrumbadminton.web.id row), tenant_schema_contracts, usage metering
-- history (keyed by client, not tenant), and the audit logs
-- (auth_audit_log / admin_audit_log keep their history).

BEGIN;

-- ---------- project_centrum transactional data (children first) ----------
DELETE FROM project_centrum.sports_payments       WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_kantin_sale_items WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_kantin_sales   WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_kantin_stock_movements WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_member_topups  WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_bookings       WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_recurring_series WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_court_blocks   WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_expenses       WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_staff_payments WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_inventory      WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_kantin_products WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_members        WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.sports_customers      WHERE tenant_id = 'centrum';
DELETE FROM project_centrum.tenant_records        WHERE tenant_id = 'centrum';

-- ---------- public centrum-scoped operational data ----------
DELETE FROM public.staff_sessions                    WHERE tenant_id = 'centrum';
DELETE FROM public.staff_mfa                         WHERE tenant_id = 'centrum';
DELETE FROM public.staff_mfa_enrollment_capabilities WHERE tenant_id = 'centrum';
DELETE FROM public.push_subscriptions                WHERE tenant_id = 'centrum';
DELETE FROM public.agent_reminders                   WHERE tenant_id = 'centrum';
DELETE FROM public.agent_tool_approvals              WHERE tenant_id = 'centrum';
DELETE FROM public.report_jobs                       WHERE tenant_id = 'centrum';
DELETE FROM public.report_objects                    WHERE tenant_id = 'centrum';
DELETE FROM public.notify_jobs                       WHERE tenant_id = 'centrum';
DELETE FROM public.tenant_records                    WHERE tenant_id = 'centrum';
-- Note: report_objects rows are gone; any Excel files they pointed at
-- remain orphaned in the reports storage bucket (harmless, sweep later).

-- ---------- OPTIONAL: also wipe courts + pricing (uncomment to enable) ----------
-- DELETE FROM project_centrum.sports_facilities   WHERE tenant_id = 'centrum';
-- DELETE FROM project_centrum.sports_pricing_rules WHERE tenant_id = 'centrum';

-- ---------- all existing staff accounts (incl. dummy) ----------
DELETE FROM project_centrum.sports_users WHERE tenant_id = 'centrum';

-- ---------- new accounts (EDIT THESE VALUES FIRST) ----------
-- bcrypt cost 10, same as the app's HashPassword. Login verifies with
-- bcrypt.CompareHashAndPassword, so pgcrypto 'bf' hashes work as-is.
INSERT INTO project_centrum.sports_users
    (tenant_id, email, password_hash, role, full_name, phone, is_active)
VALUES
    ('centrum', 'OWNER_EMAIL',    crypt('OWNER_PASSWORD',    gen_salt('bf', 10)), 'owner',   'OWNER_NAME',   '', true),
    ('centrum', 'PEGAWAI_EMAIL',  crypt('PEGAWAI_PASSWORD',  gen_salt('bf', 10)), 'pegawai', 'PEGAWAI_NAME', '', true);

-- ---------- verification (check output before it commits) ----------
SELECT email, role, full_name, is_active
FROM project_centrum.sports_users
WHERE tenant_id = 'centrum'
ORDER BY role DESC, email;

SELECT
  (SELECT count(*) FROM project_centrum.sports_bookings  WHERE tenant_id = 'centrum') AS bookings,
  (SELECT count(*) FROM project_centrum.sports_payments  WHERE tenant_id = 'centrum') AS payments,
  (SELECT count(*) FROM project_centrum.sports_users     WHERE tenant_id = 'centrum') AS users,
  (SELECT count(*) FROM project_centrum.sports_facilities WHERE tenant_id = 'centrum') AS courts_kept,
  (SELECT count(*) FROM public.staff_sessions            WHERE tenant_id = 'centrum') AS sessions;

COMMIT;
