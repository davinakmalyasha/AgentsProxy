-- 0001_init.sql — D'Blessing Kost project schema (project_dblessing).
--
-- Greenfield: every table is created fresh in the project schema by the
-- migrator (search_path is set to the project schema). Conventions follow
-- projects/README.md: tenant_id on every table, ENABLE+FORCE RLS with a
-- tenant isolation policy, explicit app_runtime grants (auto_grant=false),
-- `<slug>_*` table prefix, money as integer rupiah (never float).
--
-- Table map:
--   dblessing_users               owner | pegawai | penyewa accounts
--   dblessing_invitations         expiring single-use invite tokens
--   dblessing_room_types          catalog types (Tipe A/B/C...) + base price
--   dblessing_rooms               physical units (floor + room number)
--   dblessing_room_price_history  price changes never rewrite old leases
--   dblessing_tenant_profiles     emergency contact etc. per penyewa user
--   dblessing_leases              one active lease per room and per user
--   dblessing_documents           private files (proofs, KTP, agreements)
--   dblessing_invoices            monthly billing (+ snapshot room label)
--   dblessing_invoice_items       rent / deposit / utilities / other lines
--   dblessing_payments            pending claims + confirmed payments
--   dblessing_deposit_movements   deposit collected/applied/refunded ledger
--   dblessing_moves               room-change requests
--   dblessing_tickets             complaints + maintenance tickets
--   dblessing_ticket_replies      ticket threads (internal notes allowed)
--   dblessing_announcements       staff-published, optionally per floor
--   dblessing_cameras             CCTV registry (no streaming in-app)
--   dblessing_camera_checks       who checked which camera, and when
--   dblessing_leads               landing/chatbot inquiries pipeline
--   dblessing_notifications       per-user inbox (the honest fallback
--                                 channel when push/email drivers are off)
--   dblessing_reminder_sends      idempotent reminder delivery ledger
--   dblessing_audit_log           append-only actor audit trail
--   dblessing_daily_closings      pegawai daily cash reconciliation
--   dblessing_settings            single-row kos profile + payment info
--
-- tenant_records is created by 0002 (the always-on records surface).

-- ---------------------------------------------------------------------------
-- Users & invitations
-- ---------------------------------------------------------------------------

CREATE TABLE dblessing_users (
  id                      uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id               text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  email                   text NOT NULL,
  -- Nullable: Google-only accounts have no password. password_login_enabled
  -- lets the owner disable password login for one account independently.
  password_hash           text,
  password_login_enabled  boolean NOT NULL DEFAULT true,
  google_sub              text,
  role                    text NOT NULL CHECK (role IN ('owner', 'pegawai', 'penyewa')),
  full_name               text NOT NULL DEFAULT '',
  phone                   text NOT NULL DEFAULT '',
  is_active               boolean NOT NULL DEFAULT true,
  email_reminders_enabled boolean NOT NULL DEFAULT true,
  -- Set when the password was chosen by someone else (owner-created
  -- penyewa, owner/admin reset): the portal forces a change at first
  -- login. Cleared when the user sets their own password.
  must_change_password    boolean NOT NULL DEFAULT false,
  created_at              timestamptz NOT NULL DEFAULT now(),
  updated_at              timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, email),
  UNIQUE (tenant_id, id),
  -- Login lookups lowercase the email; enforce the invariant in the DB
  -- so no insert path can create an unreachable mixed-case shadow row.
  CHECK (email = lower(email) AND email LIKE '%@%')
);
CREATE INDEX dblessing_users_tenant_idx ON dblessing_users (tenant_id);
CREATE UNIQUE INDEX dblessing_users_google_sub_idx
  ON dblessing_users (tenant_id, google_sub)
  WHERE google_sub IS NOT NULL;

CREATE TABLE dblessing_invitations (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id      text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  email          text NOT NULL,
  role           text NOT NULL CHECK (role IN ('pegawai', 'penyewa')),
  -- SHA-256 hex of the raw token (platform auth.HashToken shape). The
  -- format CHECK makes storing a raw/guessable token a hard error.
  token_hash     text NOT NULL UNIQUE CHECK (token_hash ~ '^[0-9a-f]{64}$'),
  full_name      text NOT NULL DEFAULT '',
  phone          text NOT NULL DEFAULT '',
  expires_at     timestamptz NOT NULL,
  accepted_at    timestamptz,
  accepted_by    uuid,
  revoked_at     timestamptz,
  created_by     text NOT NULL DEFAULT '',
  created_at     timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (tenant_id, accepted_by) REFERENCES dblessing_users (tenant_id, id) ON DELETE SET NULL,
  CHECK (email = lower(email) AND email LIKE '%@%'),
  CHECK (expires_at > created_at),
  CHECK ((accepted_at IS NULL) = (accepted_by IS NULL)),
  CHECK (revoked_at IS NULL OR accepted_at IS NULL)
);
CREATE INDEX dblessing_invitations_tenant_idx ON dblessing_invitations (tenant_id);
-- At most one outstanding invitation per (tenant, email, role): accepting
-- or revoking frees the slot, a second outstanding invite cannot exist.
CREATE UNIQUE INDEX dblessing_invitations_pending_idx
  ON dblessing_invitations (tenant_id, lower(email), role)
  WHERE accepted_at IS NULL AND revoked_at IS NULL;

-- ---------------------------------------------------------------------------
-- Rooms: types, physical units, price history
-- ---------------------------------------------------------------------------

CREATE TABLE dblessing_room_types (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id      text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  name           text NOT NULL,
  description    text NOT NULL DEFAULT '',
  base_price_idr bigint NOT NULL CHECK (base_price_idr >= 0),
  capacity       int NOT NULL DEFAULT 1 CHECK (capacity >= 1),
  size_m2        numeric(8, 1),
  photo_url      text NOT NULL DEFAULT '',
  amenities      jsonb NOT NULL DEFAULT '[]'::jsonb,
  status         text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'paused')),
  sort_order     int NOT NULL DEFAULT 0,
  created_at     timestamptz NOT NULL DEFAULT now(),
  updated_at     timestamptz NOT NULL DEFAULT now(),
  deleted_at     timestamptz,
  deleted_by     text,
  UNIQUE (tenant_id, id),
  CHECK (jsonb_typeof(amenities) = 'array')
);
CREATE INDEX dblessing_room_types_tenant_idx
  ON dblessing_room_types (tenant_id, sort_order, name);

CREATE TABLE dblessing_rooms (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id    text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  room_type_id uuid NOT NULL,
  floor        int NOT NULL CHECK (floor >= 1),
  room_number  text NOT NULL,
  status       text NOT NULL DEFAULT 'vacant'
                 CHECK (status IN ('vacant', 'occupied', 'maintenance', 'cleaning', 'reserved')),
  photo_url    text NOT NULL DEFAULT '',
  notes        text NOT NULL DEFAULT '',
  created_at   timestamptz NOT NULL DEFAULT now(),
  updated_at   timestamptz NOT NULL DEFAULT now(),
  deleted_at   timestamptz,
  deleted_by   text,
  UNIQUE (tenant_id, id),
  FOREIGN KEY (tenant_id, room_type_id) REFERENCES dblessing_room_types (tenant_id, id) ON DELETE RESTRICT
);
-- Partial: a tombstoned room number can be reused; live ones cannot clash.
CREATE UNIQUE INDEX dblessing_rooms_live_number_idx
  ON dblessing_rooms (tenant_id, floor, room_number) WHERE deleted_at IS NULL;
CREATE INDEX dblessing_rooms_tenant_floor_idx
  ON dblessing_rooms (tenant_id, floor, status);

CREATE TABLE dblessing_room_price_history (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id      text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  room_type_id   uuid NOT NULL,
  price_idr      bigint NOT NULL CHECK (price_idr >= 0),
  effective_from date NOT NULL,
  created_by     text NOT NULL DEFAULT '',
  created_at     timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, room_type_id, effective_from),
  FOREIGN KEY (tenant_id, room_type_id) REFERENCES dblessing_room_types (tenant_id, id) ON DELETE RESTRICT
);

-- ---------------------------------------------------------------------------
-- Tenants, leases, documents
-- ---------------------------------------------------------------------------

CREATE TABLE dblessing_tenant_profiles (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id       text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  user_id         uuid NOT NULL,
  emergency_name  text NOT NULL DEFAULT '',
  emergency_phone text NOT NULL DEFAULT '',
  ktp_number      text NOT NULL DEFAULT '',
  origin_address  text NOT NULL DEFAULT '',
  notes           text NOT NULL DEFAULT '',
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, user_id),
  FOREIGN KEY (tenant_id, user_id) REFERENCES dblessing_users (tenant_id, id) ON DELETE RESTRICT
);

CREATE TABLE dblessing_leases (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id       text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  user_id         uuid NOT NULL,
  room_id         uuid NOT NULL,
  start_date      date NOT NULL,
  end_date        date,
  -- Snapshot at signing: later price edits must never rewrite a lease.
  monthly_rent_idr bigint NOT NULL CHECK (monthly_rent_idr >= 0),
  deposit_idr     bigint NOT NULL DEFAULT 0 CHECK (deposit_idr >= 0),
  status          text NOT NULL DEFAULT 'active'
                    CHECK (status IN ('active', 'ended', 'terminated')),
  end_reason      text NOT NULL DEFAULT '',
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  CHECK (end_date IS NULL OR end_date >= start_date),
  UNIQUE (tenant_id, id),
  UNIQUE (tenant_id, id, user_id),
  UNIQUE (tenant_id, id, room_id),
  FOREIGN KEY (tenant_id, user_id) REFERENCES dblessing_users (tenant_id, id) ON DELETE RESTRICT,
  FOREIGN KEY (tenant_id, room_id) REFERENCES dblessing_rooms (tenant_id, id) ON DELETE RESTRICT
);
-- One active lease per room, and per penyewa.
CREATE UNIQUE INDEX dblessing_leases_active_room_idx
  ON dblessing_leases (tenant_id, room_id) WHERE status = 'active';
CREATE UNIQUE INDEX dblessing_leases_active_user_idx
  ON dblessing_leases (tenant_id, user_id) WHERE status = 'active';
CREATE INDEX dblessing_leases_tenant_status_idx
  ON dblessing_leases (tenant_id, status, start_date);
CREATE INDEX dblessing_leases_tenant_end_idx
  ON dblessing_leases (tenant_id, status, end_date);

CREATE TABLE dblessing_documents (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id       text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  owner_user_id   uuid,
  lease_id        uuid,
  kind            text NOT NULL CHECK (kind IN ('payment_proof', 'ktp', 'agreement', 'other')),
  storage_path    text NOT NULL,
  storage_bucket  text NOT NULL DEFAULT '',
  original_filename text NOT NULL DEFAULT '',
  checksum_sha256 text NOT NULL DEFAULT '',
  content_type    text NOT NULL DEFAULT '',
  size_bytes      bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
  uploaded_by     text NOT NULL DEFAULT '',
  created_at      timestamptz NOT NULL DEFAULT now(),
  deleted_at      timestamptz,
  deleted_by      text
);
CREATE INDEX dblessing_documents_tenant_idx
  ON dblessing_documents (tenant_id, kind, created_at DESC);
ALTER TABLE dblessing_documents ADD CONSTRAINT dblessing_documents_owner_fk
  FOREIGN KEY (tenant_id, owner_user_id) REFERENCES dblessing_users (tenant_id, id) ON DELETE RESTRICT;
ALTER TABLE dblessing_documents ADD CONSTRAINT dblessing_documents_lease_fk
  FOREIGN KEY (tenant_id, lease_id) REFERENCES dblessing_leases (tenant_id, id) ON DELETE RESTRICT;
ALTER TABLE dblessing_documents ADD CONSTRAINT dblessing_documents_tenant_id_uq
  UNIQUE (tenant_id, id);

-- ---------------------------------------------------------------------------
-- Billing: invoices, items, payments, deposits
-- ---------------------------------------------------------------------------

CREATE TABLE dblessing_invoices (
  id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id           text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  lease_id            uuid NOT NULL,
  user_id             uuid NOT NULL,
  -- Human label frozen at generation ("Lt.1 · 103"), survives later edits.
  room_label          text NOT NULL DEFAULT '',
  period_start        date NOT NULL,
  period_end          date NOT NULL,
  due_date            date NOT NULL,
  total_idr           bigint NOT NULL CHECK (total_idr >= 0),
  paid_idr            bigint NOT NULL DEFAULT 0 CHECK (paid_idr >= 0),
  status              text NOT NULL DEFAULT 'issued' CHECK (status IN ('issued', 'void')),
  void_reason         text NOT NULL DEFAULT '',
  generated_by        text NOT NULL DEFAULT '',
  created_at          timestamptz NOT NULL DEFAULT now(),
  updated_at          timestamptz NOT NULL DEFAULT now(),
  CHECK (period_end >= period_start),
  CHECK (paid_idr <= total_idr),
  UNIQUE (tenant_id, id),
  FOREIGN KEY (tenant_id, lease_id, user_id)
    REFERENCES dblessing_leases (tenant_id, id, user_id) ON DELETE RESTRICT
);
-- One live invoice per lease-period; voiding frees the period to regenerate.
CREATE UNIQUE INDEX dblessing_invoices_live_period_idx
  ON dblessing_invoices (tenant_id, lease_id, period_start) WHERE status = 'issued';
CREATE INDEX dblessing_invoices_tenant_due_idx
  ON dblessing_invoices (tenant_id, status, due_date);
CREATE INDEX dblessing_invoices_user_idx
  ON dblessing_invoices (tenant_id, user_id, period_start DESC);

CREATE TABLE dblessing_invoice_items (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id   text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  invoice_id  uuid NOT NULL,
  kind        text NOT NULL CHECK (kind IN ('rent', 'deposit', 'electricity', 'water', 'other', 'late_fee')),
  label       text NOT NULL DEFAULT '',
  -- Signed: negative lines are discounts/credits. Late fees are never
  -- negative; rent/deposit negativity is rejected by app validation
  -- plus total_idr >= 0 on the invoice.
  amount_idr  bigint NOT NULL CHECK (amount_idr <> 0 AND (kind <> 'late_fee' OR amount_idr > 0)),
  created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX dblessing_invoice_items_invoice_idx
  ON dblessing_invoice_items (invoice_id);
ALTER TABLE dblessing_invoice_items ADD CONSTRAINT dblessing_invoice_items_invoice_fk
  FOREIGN KEY (tenant_id, invoice_id) REFERENCES dblessing_invoices (tenant_id, id) ON DELETE RESTRICT;

CREATE TABLE dblessing_payments (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id         text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  invoice_id        uuid NOT NULL,
  -- Tenant who claimed (null for staff-recorded cash).
  payer_user_id     uuid,
  amount_idr        bigint NOT NULL CHECK (amount_idr > 0),
  method            text NOT NULL DEFAULT 'other'
                      CHECK (method IN ('cash', 'qris', 'transfer', 'other')),
  -- pending = tenant claim awaiting staff decision; only confirmed
  -- payments ever increment invoices.paid_idr.
  status            text NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'confirmed', 'declined', 'voided')),
  proof_document_id uuid,
  reference         text NOT NULL DEFAULT '',
  note              text NOT NULL DEFAULT '',
  recorded_by       text NOT NULL DEFAULT '',
  confirmed_by      text NOT NULL DEFAULT '',
  confirmed_at      timestamptz,
  declined_reason   text NOT NULL DEFAULT '',
  -- Client-supplied, so a retried submit never double-claims.
  idempotency_key   text,
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, id),
  FOREIGN KEY (tenant_id, invoice_id) REFERENCES dblessing_invoices (tenant_id, id) ON DELETE RESTRICT,
  FOREIGN KEY (tenant_id, payer_user_id) REFERENCES dblessing_users (tenant_id, id) ON DELETE RESTRICT,
  FOREIGN KEY (tenant_id, proof_document_id) REFERENCES dblessing_documents (tenant_id, id) ON DELETE RESTRICT
);
CREATE INDEX dblessing_payments_payer_idx
  ON dblessing_payments (tenant_id, payer_user_id, created_at DESC);
CREATE INDEX dblessing_payments_invoice_idx
  ON dblessing_payments (tenant_id, invoice_id, status);
CREATE UNIQUE INDEX dblessing_payments_idempotency_idx
  ON dblessing_payments (tenant_id, idempotency_key)
  WHERE idempotency_key IS NOT NULL AND idempotency_key <> '';

CREATE TABLE dblessing_deposit_movements (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id   text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  lease_id    uuid NOT NULL,
  user_id     uuid NOT NULL,
  kind        text NOT NULL CHECK (kind IN ('collected', 'applied', 'refunded', 'forfeited')),
  amount_idr  bigint NOT NULL CHECK (amount_idr > 0),
  payment_id  uuid,
  note        text NOT NULL DEFAULT '',
  recorded_by text NOT NULL DEFAULT '',
  created_at  timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (tenant_id, lease_id) REFERENCES dblessing_leases (tenant_id, id) ON DELETE RESTRICT,
  FOREIGN KEY (tenant_id, user_id) REFERENCES dblessing_users (tenant_id, id) ON DELETE RESTRICT,
  FOREIGN KEY (tenant_id, payment_id) REFERENCES dblessing_payments (tenant_id, id) ON DELETE SET NULL
);
CREATE INDEX dblessing_deposit_movements_lease_idx
  ON dblessing_deposit_movements (tenant_id, lease_id, created_at DESC);

-- ---------------------------------------------------------------------------
-- Moves (room-change requests)
-- ---------------------------------------------------------------------------

CREATE TABLE dblessing_moves (
  id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id        text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  user_id          uuid NOT NULL,
  from_lease_id    uuid NOT NULL,
  from_room_id     uuid NOT NULL,
  to_room_id       uuid NOT NULL,
  -- Set when the move executes: the new lease created by the move.
  resulting_lease_id uuid,
  requested_start  date NOT NULL,
  -- Server-computed at decision time: new monthly rent minus old.
  price_diff_idr   bigint NOT NULL DEFAULT 0,
  status           text NOT NULL DEFAULT 'requested'
                     CHECK (status IN ('requested', 'approved', 'rejected', 'executed', 'cancelled')),
  reason           text NOT NULL DEFAULT '',
  decided_by       text NOT NULL DEFAULT '',
  decided_at       timestamptz,
  decision_note    text NOT NULL DEFAULT '',
  created_at       timestamptz NOT NULL DEFAULT now(),
  updated_at       timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (tenant_id, user_id) REFERENCES dblessing_users (tenant_id, id) ON DELETE RESTRICT,
  -- from_room must be the room of the from-lease (composite coherence).
  FOREIGN KEY (tenant_id, from_lease_id, from_room_id)
    REFERENCES dblessing_leases (tenant_id, id, room_id) ON DELETE RESTRICT,
  FOREIGN KEY (tenant_id, to_room_id) REFERENCES dblessing_rooms (tenant_id, id) ON DELETE RESTRICT,
  FOREIGN KEY (tenant_id, resulting_lease_id) REFERENCES dblessing_leases (tenant_id, id) ON DELETE SET NULL
);
CREATE INDEX dblessing_moves_tenant_status_idx
  ON dblessing_moves (tenant_id, status, created_at DESC);

-- ---------------------------------------------------------------------------
-- Tickets (complaints + maintenance), announcements, CCTV
-- ---------------------------------------------------------------------------

CREATE TABLE dblessing_cameras (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id       text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  label           text NOT NULL,
  floor           int NOT NULL CHECK (floor >= 1),
  position        text NOT NULL DEFAULT '',
  vendor          text NOT NULL DEFAULT '',
  status          text NOT NULL DEFAULT 'unknown'
                    CHECK (status IN ('online', 'offline', 'maintenance', 'unknown')),
  notes           text NOT NULL DEFAULT '',
  last_checked_at timestamptz,
  last_checked_by text NOT NULL DEFAULT '',
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  deleted_at      timestamptz,
  deleted_by      text,
  UNIQUE (tenant_id, id)
);
CREATE INDEX dblessing_cameras_tenant_floor_idx
  ON dblessing_cameras (tenant_id, floor, status);

CREATE TABLE dblessing_camera_checks (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id   text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  camera_id   uuid NOT NULL,
  status      text NOT NULL CHECK (status IN ('online', 'offline', 'maintenance')),
  note        text NOT NULL DEFAULT '',
  checked_by  text NOT NULL DEFAULT '',
  created_at  timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (tenant_id, camera_id) REFERENCES dblessing_cameras (tenant_id, id) ON DELETE RESTRICT
);
CREATE INDEX dblessing_camera_checks_camera_idx
  ON dblessing_camera_checks (camera_id, created_at DESC);

CREATE TABLE dblessing_tickets (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id         text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  user_id           uuid NOT NULL,
  type              text NOT NULL CHECK (type IN ('complaint', 'maintenance')),
  category          text NOT NULL DEFAULT '',
  title             text NOT NULL,
  body              text NOT NULL DEFAULT '',
  priority          text NOT NULL DEFAULT 'normal'
                      CHECK (priority IN ('low', 'normal', 'high', 'urgent')),
  status            text NOT NULL DEFAULT 'open'
                      CHECK (status IN ('open', 'assigned', 'in_progress', 'resolved', 'closed', 'rejected')),
  assigned_to       uuid,
  camera_id         uuid,
  photo_document_id uuid,
  resolution_note   text NOT NULL DEFAULT '',
  resolved_at       timestamptz,
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  deleted_at        timestamptz,
  deleted_by        text,
  UNIQUE (tenant_id, id),
  FOREIGN KEY (tenant_id, user_id) REFERENCES dblessing_users (tenant_id, id) ON DELETE RESTRICT,
  FOREIGN KEY (tenant_id, assigned_to) REFERENCES dblessing_users (tenant_id, id) ON DELETE SET NULL,
  FOREIGN KEY (tenant_id, camera_id) REFERENCES dblessing_cameras (tenant_id, id) ON DELETE SET NULL,
  FOREIGN KEY (tenant_id, photo_document_id) REFERENCES dblessing_documents (tenant_id, id) ON DELETE SET NULL
);
CREATE INDEX dblessing_tickets_tenant_status_idx
  ON dblessing_tickets (tenant_id, status, priority, created_at DESC);
CREATE INDEX dblessing_tickets_user_idx
  ON dblessing_tickets (tenant_id, user_id, created_at DESC);

CREATE TABLE dblessing_ticket_replies (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id       text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  ticket_id       uuid NOT NULL,
  author_user_id  uuid,
  author_role     text NOT NULL DEFAULT '',
  body            text NOT NULL,
  is_internal     boolean NOT NULL DEFAULT false,
  created_at      timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (tenant_id, ticket_id) REFERENCES dblessing_tickets (tenant_id, id) ON DELETE RESTRICT,
  FOREIGN KEY (tenant_id, author_user_id) REFERENCES dblessing_users (tenant_id, id) ON DELETE SET NULL
);
CREATE INDEX dblessing_ticket_replies_ticket_idx
  ON dblessing_ticket_replies (ticket_id, created_at);

CREATE TABLE dblessing_announcements (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id    text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  title        text NOT NULL,
  body         text NOT NULL DEFAULT '',
  pinned       boolean NOT NULL DEFAULT false,
  audience     text NOT NULL DEFAULT 'all' CHECK (audience IN ('all', 'floor')),
  floor        int CHECK (floor IS NULL OR floor >= 1),
  published_at timestamptz NOT NULL DEFAULT now(),
  expires_at   timestamptz,
  created_by   text NOT NULL DEFAULT '',
  created_at   timestamptz NOT NULL DEFAULT now(),
  updated_at   timestamptz NOT NULL DEFAULT now(),
  deleted_at   timestamptz,
  deleted_by   text,
  CHECK (audience = 'all' OR floor IS NOT NULL)
);
CREATE INDEX dblessing_announcements_tenant_idx
  ON dblessing_announcements (tenant_id, pinned DESC, published_at DESC);

-- ---------------------------------------------------------------------------
-- Leads, notifications, reminder ledger, audit, daily closings, settings
-- ---------------------------------------------------------------------------

CREATE TABLE dblessing_leads (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id         text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  name              text NOT NULL DEFAULT '',
  whatsapp          text NOT NULL DEFAULT '',
  email             text NOT NULL DEFAULT '',
  room_type_id      uuid,
  floor_pref        int CHECK (floor_pref IS NULL OR floor_pref >= 1),
  budget_idr        bigint CHECK (budget_idr IS NULL OR budget_idr >= 0),
  move_in_date      date,
  source            text NOT NULL DEFAULT '',
  utm_source        text NOT NULL DEFAULT '',
  utm_medium        text NOT NULL DEFAULT '',
  utm_campaign      text NOT NULL DEFAULT '',
  notes             text NOT NULL DEFAULT '',
  status            text NOT NULL DEFAULT 'new'
                      CHECK (status IN ('new', 'contacted', 'visit', 'converted', 'lost')),
  converted_user_id uuid,
  dedupe_key        text NOT NULL DEFAULT '',
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (tenant_id, room_type_id) REFERENCES dblessing_room_types (tenant_id, id) ON DELETE SET NULL,
  FOREIGN KEY (tenant_id, converted_user_id) REFERENCES dblessing_users (tenant_id, id) ON DELETE SET NULL
);
CREATE INDEX dblessing_leads_tenant_status_idx
  ON dblessing_leads (tenant_id, status, created_at DESC);
-- Public-form idempotency: a double-submit carries the same dedupe key.
CREATE UNIQUE INDEX dblessing_leads_dedupe_idx
  ON dblessing_leads (tenant_id, dedupe_key) WHERE dedupe_key <> '';

CREATE TABLE dblessing_notifications (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id   text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  user_id     uuid NOT NULL,
  kind        text NOT NULL DEFAULT '',
  title       text NOT NULL DEFAULT '',
  body        text NOT NULL DEFAULT '',
  link        text NOT NULL DEFAULT '',
  is_read     boolean NOT NULL DEFAULT false,
  read_at     timestamptz,
  dedupe_key  text NOT NULL DEFAULT '',
  created_at  timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (tenant_id, user_id) REFERENCES dblessing_users (tenant_id, id) ON DELETE CASCADE
);
CREATE INDEX dblessing_notifications_inbox_idx
  ON dblessing_notifications (tenant_id, user_id, is_read, created_at DESC);
CREATE UNIQUE INDEX dblessing_notifications_dedupe_idx
  ON dblessing_notifications (tenant_id, user_id, dedupe_key)
  WHERE dedupe_key <> '';

CREATE TABLE dblessing_reminder_sends (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id         text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  invoice_id        uuid NOT NULL,
  stage             text NOT NULL,
  channel           text NOT NULL CHECK (channel IN ('email', 'push', 'inbox', 'whatsapp')),
  status            text NOT NULL DEFAULT 'claimed'
                      CHECK (status IN ('claimed', 'sent', 'failed', 'skipped_not_configured', 'dead')),
  attempts          int NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  provider_message_id text NOT NULL DEFAULT '',
  error             text NOT NULL DEFAULT '',
  sent_at           timestamptz,
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, invoice_id, stage, channel),
  FOREIGN KEY (tenant_id, invoice_id) REFERENCES dblessing_invoices (tenant_id, id) ON DELETE RESTRICT
);
CREATE INDEX dblessing_reminder_sends_status_idx
  ON dblessing_reminder_sends (tenant_id, status, updated_at);

CREATE TABLE dblessing_audit_log (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id      text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  actor_user_id  text NOT NULL DEFAULT '',
  actor_role     text NOT NULL DEFAULT '',
  action         text NOT NULL,
  entity_type    text NOT NULL DEFAULT '',
  entity_id      text NOT NULL DEFAULT '',
  before_data    jsonb NOT NULL DEFAULT '{}'::jsonb,
  after_data     jsonb NOT NULL DEFAULT '{}'::jsonb,
  request_id     text NOT NULL DEFAULT '',
  ip             text NOT NULL DEFAULT '',
  created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX dblessing_audit_log_tenant_created_idx
  ON dblessing_audit_log (tenant_id, created_at DESC);
CREATE INDEX dblessing_audit_log_entity_idx
  ON dblessing_audit_log (tenant_id, entity_type, entity_id, created_at DESC);

CREATE TABLE dblessing_daily_closings (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id         text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  closing_date      date NOT NULL,
  expected_cash_idr bigint NOT NULL DEFAULT 0,
  counted_cash_idr  bigint NOT NULL DEFAULT 0,
  difference_idr    bigint NOT NULL DEFAULT 0,
  note              text NOT NULL DEFAULT '',
  submitted_by      text NOT NULL DEFAULT '',
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, closing_date)
);

CREATE TABLE dblessing_settings (
  tenant_id             text PRIMARY KEY REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  kos_name              text NOT NULL DEFAULT '',
  tagline               text NOT NULL DEFAULT '',
  description           text NOT NULL DEFAULT '',
  address               text NOT NULL DEFAULT '',
  maps_query            text NOT NULL DEFAULT '',
  whatsapp              text NOT NULL DEFAULT '',
  email                 text NOT NULL DEFAULT '',
  hero_image_url        text NOT NULL DEFAULT '',
  gallery_urls          jsonb NOT NULL DEFAULT '[]'::jsonb,
  -- Payment instructions are owner-session-only edits (see settings
  -- feature): a leaked client token must never be able to swap these.
  qris_image_url        text NOT NULL DEFAULT '',
  bank_instructions     text NOT NULL DEFAULT '',
  house_rules           text NOT NULL DEFAULT '',
  facilities_public     jsonb NOT NULL DEFAULT '[]'::jsonb,
  faq                   jsonb NOT NULL DEFAULT '[]'::jsonb,
  late_fee_enabled      boolean NOT NULL DEFAULT false,
  late_fee_grace_days   int NOT NULL DEFAULT 3 CHECK (late_fee_grace_days >= 0),
  late_fee_amount_idr   bigint NOT NULL DEFAULT 0 CHECK (late_fee_amount_idr >= 0),
  late_fee_percent      numeric(5, 2) NOT NULL DEFAULT 0 CHECK (late_fee_percent >= 0 AND late_fee_percent <= 100),
  reminder_email_enabled boolean NOT NULL DEFAULT true,
  created_at            timestamptz NOT NULL DEFAULT now(),
  updated_at            timestamptz NOT NULL DEFAULT now(),
  CHECK (jsonb_typeof(gallery_urls) = 'array'),
  CHECK (jsonb_typeof(facilities_public) = 'array'),
  CHECK (jsonb_typeof(faq) = 'array')
);

-- ---------------------------------------------------------------------------
-- RLS + grants (auto_grant=false: every table is deliberate)
-- ---------------------------------------------------------------------------

DO $$
DECLARE
  t text;
BEGIN
  FOREACH t IN ARRAY ARRAY[
    'dblessing_users',
    'dblessing_invitations',
    'dblessing_room_types',
    'dblessing_rooms',
    'dblessing_room_price_history',
    'dblessing_tenant_profiles',
    'dblessing_leases',
    'dblessing_documents',
    'dblessing_invoices',
    'dblessing_invoice_items',
    'dblessing_payments',
    'dblessing_deposit_movements',
    'dblessing_moves',
    'dblessing_cameras',
    'dblessing_camera_checks',
    'dblessing_tickets',
    'dblessing_ticket_replies',
    'dblessing_announcements',
    'dblessing_leads',
    'dblessing_notifications',
    'dblessing_reminder_sends',
    'dblessing_audit_log',
    'dblessing_daily_closings',
    'dblessing_settings'
  ]
  LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
    EXECUTE format(
      'CREATE POLICY %I_isolation ON %I FOR ALL '
      'USING (tenant_id = (SELECT current_setting(''app.tenant_id'', true))) '
      'WITH CHECK (tenant_id = (SELECT current_setting(''app.tenant_id'', true)))',
      t, t);
    EXECUTE format(
      'GRANT SELECT, INSERT, UPDATE, DELETE ON %I TO app_runtime', t);
  END LOOP;
END $$;

-- Hardening pass (audit S-M6): runtime may never hard-delete dblessing
-- rows (all deletes are tombstones/status transitions in app code) and
-- may never rewrite audit history. Grants above are blanket per-table;
-- these revokes narrow them for every runtime writer.
REVOKE DELETE ON
  dblessing_users, dblessing_invitations, dblessing_room_types,
  dblessing_rooms, dblessing_room_price_history, dblessing_tenant_profiles,
  dblessing_leases, dblessing_documents, dblessing_invoices,
  dblessing_invoice_items, dblessing_payments, dblessing_deposit_movements,
  dblessing_moves, dblessing_cameras, dblessing_camera_checks,
  dblessing_tickets, dblessing_ticket_replies, dblessing_announcements,
  dblessing_leads, dblessing_notifications, dblessing_reminder_sends,
  dblessing_audit_log, dblessing_daily_closings, dblessing_settings
  FROM app_runtime;
REVOKE UPDATE ON dblessing_audit_log FROM app_runtime;
