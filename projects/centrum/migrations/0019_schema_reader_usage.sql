-- 0019_schema_reader_usage.sql — the read-only CI schema checker must be
-- able to resolve project objects. No table privileges are granted; catalog
-- inspection stays read-only and project data remains inaccessible.

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'schema_reader') THEN
    GRANT USAGE ON SCHEMA project_centrum TO schema_reader;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'platform_admin') THEN
    GRANT USAGE ON SCHEMA project_centrum TO platform_admin;
  END IF;
END $$;
