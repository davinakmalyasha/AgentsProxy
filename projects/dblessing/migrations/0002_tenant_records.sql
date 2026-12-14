-- 0002_tenant_records.sql — the always-on records table for D'Blessing.
--
-- Identical contract to Centrum's 0002 (copied deliberately): the project
-- router mounts /records unconditionally, so every project schema must
-- carry tenant_records with the same tenant policy. See projects/README.md.

CREATE TABLE tenant_records (
  id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id  text NOT NULL REFERENCES public.clients(tenant_id) ON DELETE CASCADE,
  vertical   text NOT NULL,
  kind       text NOT NULL,
  title      text NOT NULL DEFAULT '',
  slug       text NOT NULL DEFAULT '',
  payload    jsonb NOT NULL DEFAULT '{}'::jsonb,
  status     text NOT NULL DEFAULT 'active',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX tenant_records_tenant_vertical_kind_idx
  ON tenant_records (tenant_id, vertical, kind);
CREATE INDEX tenant_records_slug_idx
  ON tenant_records (slug);
CREATE INDEX tenant_records_payload_gin_idx
  ON tenant_records USING GIN (payload);
CREATE INDEX tenant_records_list_idx
  ON tenant_records (tenant_id, vertical, status, created_at DESC, id DESC);
CREATE INDEX tenant_records_kind_list_idx
  ON tenant_records (tenant_id, vertical, kind, status, created_at DESC, id DESC);

ALTER TABLE tenant_records ENABLE ROW LEVEL SECURITY;
ALTER TABLE tenant_records FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_records_isolation ON tenant_records
  FOR ALL
  USING (tenant_id = (SELECT current_setting('app.tenant_id', true)))
  WITH CHECK (tenant_id = (SELECT current_setting('app.tenant_id', true)));

GRANT SELECT, INSERT, UPDATE, DELETE ON tenant_records TO app_runtime;
