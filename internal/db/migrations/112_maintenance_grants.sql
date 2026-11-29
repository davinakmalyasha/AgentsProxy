-- 112_maintenance_grants.sql — let the janitor purge post-101 tables.
--
-- Migration 110 extends private.maintenance_tick_v2(), which runs as
-- maintenance_owner, with DELETEs from staff_mfa_enrollment_capabilities
-- (created in 107) and quota_reservations (created in 106). Migration 101's
-- grant list predates both tables, so the hourly tick failed with
-- "permission denied for table staff_mfa_enrollment_capabilities" and never
-- purged expired capabilities or old quota reservations.
--
-- Grant only the two tables the fixed-cutoff function touches. The function
-- remains SECURITY DEFINER owned by maintenance_owner; no runtime role gets
-- these grants.

GRANT SELECT, DELETE
  ON public.staff_mfa_enrollment_capabilities
  TO maintenance_owner;

GRANT SELECT, DELETE
  ON public.quota_reservations
  TO maintenance_owner;

COMMENT ON FUNCTION private.maintenance_tick_v2() IS
  'Hourly retention sweep. Owner: maintenance_owner. Deletes only fixed-cutoff rows; grants for the post-101 tables live in migration 112.';
