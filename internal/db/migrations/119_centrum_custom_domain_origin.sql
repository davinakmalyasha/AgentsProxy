-- 119_centrum_custom_domain_origin.sql — register Centrum's custom domain.
--
-- Centrum's production frontend moved from centrum-badminton.vercel.app
-- to centrumbadminton.web.id. frontend_origins (058) is the CORS/origin
-- registry the resolver reads at boot (60s refresh), so the new origin
-- must exist as a row before browsers on the new domain are allowed.
--
-- Additive only: the vercel.app row from 058 stays in place so the old
-- origin keeps working during DNS cutover (and as an instant rollback).
-- Remove it later via the admin origins API once the custom domain has
-- served production traffic cleanly. Insert only where the client
-- exists, mirroring 058, so fresh/dev databases seed nothing.

INSERT INTO frontend_origins (tenant_id, origin, label, created_by)
SELECT 'centrum', 'https://centrumbadminton.web.id', 'centrum prod frontend (custom domain)', 'migration-119'
WHERE EXISTS (SELECT 1 FROM clients WHERE tenant_id = 'centrum')
ON CONFLICT (tenant_id, origin) DO NOTHING;
