-- seed-dblessing-demo.sql — DEMO DATA ONLY. Never run against a
-- production database with real tenants. Safe to re-run (inserts are
-- ON CONFLICT DO NOTHING on natural keys).
--
-- Creates a walkable demo kos in schema project_dblessing:
--   * settings (demo kos profile, reminder email ON — delivery still
--     depends on Resend env at the backend)
--   * room types A/B/C + 16 rooms (Lt.1 101-108, Lt.2 201-208)
--   * owner    demo-owner@dblessing.demo    / demo-owner-123
--   * pegawai  demo-staff@dblessing.demo    / demo-staff-123
--   * 3 penyewa demo-penyewa1..3@dblessing.demo / demo-penyewa-123
--     with active leases, collected deposits, one unpaid (issued)
--     invoice each, and ONE pending QRIS claim on penyewa1's invoice
--     waiting for staff approval.
--
-- Run (migrations must already be applied to the target DB; use an
-- admin/superuser DSN - the same one migrations use):
--   PGOPTIONS="-c dblessing.demo_seed=1" psql "$DATABASE_ADMIN_URL" -v ON_ERROR_STOP=1 -f ops/seed-dblessing-demo.sql
--
-- Prerequisites: the public.clients row for tenant 'dblessing' must
-- already exist (every dblessing table FKs to it). Run with an ADMIN
-- (superuser) DSN - like cmd/migrate uses. The script sets
-- app.tenant_id below so RLS FORCE checks also pass on app_runtime.
--
-- The PGOPTIONS gate above is deliberate friction: without it the
-- script refuses to run.

\set ON_ERROR_STOP on

DO $$
BEGIN
  IF current_setting('dblessing.demo_seed', true) IS DISTINCT FROM '1' THEN
    RAISE EXCEPTION 'Refusing to seed demo data without PGOPTIONS dblessing.demo_seed=1';
  END IF;
END $$;

SET search_path = project_dblessing, public;
SET app.tenant_id = 'dblessing';

-- Settings ------------------------------------------------------------
INSERT INTO dblessing_settings
  (tenant_id, kos_name, tagline, address, whatsapp, email, reminder_email_enabled)
VALUES
  ('dblessing', 'D''Blessing Kost (Demo)',
   'Kos nyaman dekat kampus — data demo, bukan data asli',
   'Jl. Swasembada Barat XXI No.53, Kebon Bawang, Tanjung Priok',
   '081200000000', 'demo@dblessing.demo', true)
ON CONFLICT (tenant_id) DO NOTHING;

-- Room types -----------------------------------------------------------
INSERT INTO dblessing_room_types (tenant_id, name, description, base_price_idr, capacity, status, sort_order)
SELECT 'dblessing', v.name, v.description, v.price, v.capacity, 'active', v.sort_order
  FROM (VALUES ('Tipe A', 'Kamar luas dengan kamar mandi dalam', 1550000, 2, 1),
               ('Tipe B', 'Kamar standar kamar mandi dalam',    1440000, 1, 2),
               ('Tipe C', 'Kamar hemat bersama',                700000, 1, 3)) AS v(name, description, price, capacity, sort_order)
 WHERE NOT EXISTS (SELECT 1 FROM dblessing_room_types rt
                    WHERE rt.tenant_id = 'dblessing' AND rt.name = v.name AND rt.deleted_at IS NULL);

-- Rooms: Lt.1 101-108 (A:101-104, B:105-108), Lt.2 201-208 (C)
INSERT INTO dblessing_rooms (tenant_id, room_type_id, floor, room_number, status)
SELECT 'dblessing', rt.id, 1, lpad(n::text, 3, '0'),
       CASE n WHEN 1 THEN 'occupied' WHEN 2 THEN 'occupied' WHEN 3 THEN 'occupied' ELSE 'vacant' END
  FROM generate_series(101, 108) AS n
  JOIN dblessing_room_types rt ON rt.name = CASE WHEN n <= 104 THEN 'Tipe A' ELSE 'Tipe B' END
 WHERE rt.tenant_id = 'dblessing'
   AND NOT EXISTS (SELECT 1 FROM dblessing_rooms r0
                    WHERE r0.tenant_id = 'dblessing' AND r0.floor = 1
                      AND r0.room_number = lpad(n::text, 3, '0') AND r0.deleted_at IS NULL);

INSERT INTO dblessing_rooms (tenant_id, room_type_id, floor, room_number, status)
SELECT 'dblessing', rt.id, 2, n::text, 'vacant'
  FROM generate_series(201, 208) AS n
  JOIN dblessing_room_types rt ON rt.name = 'Tipe C'
 WHERE rt.tenant_id = 'dblessing'
   AND NOT EXISTS (SELECT 1 FROM dblessing_rooms r0
                    WHERE r0.tenant_id = 'dblessing' AND r0.floor = 2
                      AND r0.room_number = n::text AND r0.deleted_at IS NULL);

-- Users (bcrypt hashes generated with authapi.HashPassword)------------
INSERT INTO dblessing_users
  (tenant_id, email, password_hash, password_login_enabled, role, full_name, phone, is_active, must_change_password)
VALUES
  ('dblessing', 'demo-owner@dblessing.demo',    '$2a$10$Wsdkz8EiF/RaXXWysk0cNe3CGXOny1m2c6eVB1w0ibPqVaC9chVgi', true, 'owner',   'Demo Owner',    '081200000001', true, false),
  ('dblessing', 'demo-staff@dblessing.demo',    '$2a$10$vMtJZ9PIG1jinfVz/gz57e9mDte8IaoKaYtCls8ZWnsEBpSALEZPu', true, 'pegawai', 'Demo Pegawai',  '081200000002', true, false),
  ('dblessing', 'demo-penyewa1@dblessing.demo', '$2a$10$C4wbQcgJn/t2H3mwWz1vRu7d7a4SDxUR.nhiz9sNP.4sGN996jPTy', true, 'penyewa', 'Demo Penyewa 1', '081200000011', true, false),
  ('dblessing', 'demo-penyewa2@dblessing.demo', '$2a$10$C4wbQcgJn/t2H3mwWz1vRu7d7a4SDxUR.nhiz9sNP.4sGN996jPTy', true, 'penyewa', 'Demo Penyewa 2', '081200000012', true, false),
  ('dblessing', 'demo-penyewa3@dblessing.demo', '$2a$10$C4wbQcgJn/t2H3mwWz1vRu7d7a4SDxUR.nhiz9sNP.4sGN996jPTy', true, 'penyewa', 'Demo Penyewa 3', '081200000013', true, false)
ON CONFLICT (tenant_id, email) DO NOTHING;

-- Leases: penyewa1→101 (A), penyewa2→102 (A), penyewa3→103 (A) --------
INSERT INTO dblessing_leases
  (tenant_id, user_id, room_id, start_date, monthly_rent_idr, deposit_idr, status)
SELECT 'dblessing', u.id, r.id, date_trunc('month', now())::date, rt.base_price_idr, rt.base_price_idr, 'active'
  FROM (VALUES ('demo-penyewa1@dblessing.demo', '101'),
               ('demo-penyewa2@dblessing.demo', '102'),
               ('demo-penyewa3@dblessing.demo', '103')) AS m(email, room_number)
  JOIN dblessing_users u ON u.email = m.email AND u.tenant_id = 'dblessing'
  JOIN dblessing_rooms r ON r.room_number = m.room_number AND r.floor = 1 AND r.tenant_id = 'dblessing'
  JOIN dblessing_room_types rt ON rt.id = r.room_type_id
ON CONFLICT DO NOTHING;

-- Keep room status coherent with the demo leases.
UPDATE dblessing_rooms r SET status = 'occupied'
 WHERE r.tenant_id = 'dblessing' AND r.floor = 1 AND r.room_number IN ('101', '102', '103');

-- Deposit ledger: collected = one month rent per lease -----------------
INSERT INTO dblessing_deposit_movements
  (tenant_id, lease_id, user_id, kind, amount_idr, note, recorded_by)
SELECT 'dblessing', l.id, l.user_id, 'collected', l.deposit_idr,
       'Deposit demo (seed)', u.id::text
  FROM dblessing_leases l
  JOIN dblessing_users u ON u.email LIKE 'demo-penyewa%@dblessing.demo'
                       AND u.tenant_id = 'dblessing'
                       AND u.id = l.user_id
 WHERE l.tenant_id = 'dblessing'
   AND NOT EXISTS (SELECT 1 FROM dblessing_deposit_movements dm
                    WHERE dm.lease_id = l.id AND dm.kind = 'collected');

-- This-month invoices due on the 5th (issued) + rent items -------------
INSERT INTO dblessing_invoices
  (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, status, generated_by)
SELECT 'dblessing', l.id, l.user_id,
       'Lt.' || r.floor::text || ' · ' || r.room_number,
       date_trunc('month', now())::date,
       (date_trunc('month', now()) + interval '1 month - 1 day')::date,
       (date_trunc('month', now()) + interval '4 days')::date,
       l.monthly_rent_idr, 'issued', 'demo-seed'
  FROM dblessing_leases l
  JOIN dblessing_rooms r ON r.id = l.room_id AND r.tenant_id = 'dblessing'
 WHERE l.tenant_id = 'dblessing' AND l.status = 'active'
ON CONFLICT (tenant_id, lease_id, period_start) WHERE status = 'issued' DO NOTHING;

INSERT INTO dblessing_invoice_items (tenant_id, invoice_id, kind, label, amount_idr)
SELECT 'dblessing', i.id, 'rent', 'Sewa ' || i.room_label, i.total_idr
  FROM dblessing_invoices i
 WHERE i.tenant_id = 'dblessing' AND i.generated_by = 'demo-seed'
   AND NOT EXISTS (SELECT 1 FROM dblessing_invoice_items ii WHERE ii.invoice_id = i.id);

-- One pending QRIS claim (penyewa1's OWN invoice, half of this month)
-- for staff to approve. The user join must correlate to the invoice's
-- payer (i.user_id) — otherwise every demo invoice would match
-- penyewa1 and ON CONFLICT would keep an arbitrary row.
INSERT INTO dblessing_payments
  (tenant_id, invoice_id, payer_user_id, amount_idr, method, status, recorded_by, idempotency_key)
SELECT 'dblessing', i.id, i.user_id, i.total_idr / 2, 'qris', 'pending', i.user_id::text, 'demo-seed-claim-1'
  FROM dblessing_invoices i
  JOIN dblessing_users u ON u.email = 'demo-penyewa1@dblessing.demo'
                        AND u.id = i.user_id
                        AND u.tenant_id = 'dblessing'
 WHERE i.tenant_id = 'dblessing' AND i.generated_by = 'demo-seed'
ON CONFLICT (tenant_id, idempotency_key) WHERE idempotency_key IS NOT NULL AND idempotency_key <> '' DO NOTHING;
