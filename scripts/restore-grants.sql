-- restore-grants.sql — re-apply the schema USAGE grants definer functions need.
--
-- Run this AFTER the dump is restored. pg_dump reproduces owners and object
-- ACLs, but its schema-ACL reset can leave PUBLIC without USAGE on `public`.
-- Production's registry/definer roles rely on that USAGE (or an explicit
-- grant) to read `public.clients` from SECURITY DEFINER functions.
--
-- This script is restore-only. It runs against the scratch cluster in the
-- backup workflow and against a real recovery target; it is never applied to
-- a live production database.

GRANT USAGE ON SCHEMA public TO
  registry_reader, auth_definer, report_definer, quota_owner, quota_reader,
  mfa_owner, approval_owner, maintenance_owner, delivery_worker,
  delivery_caller, report_worker, app_runtime, platform_admin,
  agency_runtime, auth_runtime, schema_reader;

GRANT USAGE ON SCHEMA private TO
  registry_reader, auth_definer, report_definer, quota_owner, quota_reader,
  mfa_owner, approval_owner, maintenance_owner, delivery_worker,
  delivery_caller, report_worker, app_runtime, platform_admin,
  agency_runtime, auth_runtime, schema_reader;
