-- 113_agency_completion_and_settings.sql — backfill gaps found in E2E.
--
-- 1. projects.completion_date: portfolio cards need a real year, but the
--    API only had created_at/updated_at. Nullable; existing rows keep NULL
--    and the frontend falls back to created/updated year.
-- 2. global_settings singleton: production returned 404 when the row was
--    missing. Ensure exactly one row exists so GET /settings never 404s
--    on a fresh/reset install.

ALTER TABLE projects ADD COLUMN IF NOT EXISTS completion_date TIMESTAMPTZ;

INSERT INTO global_settings (whatsapp_number, email_contact, office_address, is_maintenance_mode)
SELECT '', '', '', FALSE
WHERE NOT EXISTS (SELECT 1 FROM global_settings);
