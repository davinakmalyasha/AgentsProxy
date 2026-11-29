-- 109_auth_audit_vocabulary.sql — align auth audit results with MFA.
--
-- Migration 100 allowed only password/session outcomes, while the live MFA
-- path already emitted mfa_required and mfa_invalid. Best-effort auditing then
-- dropped exactly the events operators need during an MFA incident.

ALTER TABLE public.auth_audit_log
  DROP CONSTRAINT IF EXISTS auth_audit_result_shape;

ALTER TABLE public.auth_audit_log
  ADD CONSTRAINT auth_audit_result_shape
  CHECK (result IN (
    'success',
    'invalid',
    'locked',
    'rate_limited',
    'inactive',
    'mfa_required',
    'mfa_invalid',
    'mfa_enrollment_required',
    'mfa_enrolled',
    'mfa_disabled',
    'recovery_codes_regenerated',
    'step_up_required'
  ));

COMMENT ON CONSTRAINT auth_audit_result_shape ON public.auth_audit_log IS
  'Bounded password, session, MFA, recovery, and step-up authentication outcomes.';
