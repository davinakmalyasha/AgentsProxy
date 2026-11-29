// Runtime role verification for production boots.
//
// DATABASE_URL is the credential every tenant request uses. If it points at
// a superuser or a BYPASSRLS role, every RLS policy in the database is
// decorative: the same client token that should see one tenant can read all
// of them. Supabase's `postgres` role is not a superuser but does carry
// BYPASSRLS, so checking rolsuper alone would miss the production-shaped
// mistake.
package db

import (
	"context"
	"fmt"
	"strings"
)

// VerifyRuntimeRole rejects a runtime connection made by a role that can
// bypass row-level security, and returns the role name for the boot log.
// It is used for DATABASE_URL, PLATFORM_DATABASE_URL and
// AGENCY_DATABASE_URL. The migration credential is deliberately separate
// and is never passed here.
func VerifyRuntimeRole(ctx context.Context, pool *Pool) (string, error) {
	return verifyRole(ctx, pool, "")
}

// VerifyExactRole rejects a DSN that connects as the wrong serving role even
// when that role is NOBYPASSRLS. A wrong role otherwise boots cleanly and
// fails only when the first admin/agency/auth request reaches its tables.
func VerifyExactRole(ctx context.Context, pool *Pool, expected string) (string, error) {
	if strings.TrimSpace(expected) == "" {
		return "", fmt.Errorf("expected runtime role is required")
	}
	return verifyRole(ctx, pool, expected)
}

func verifyRole(ctx context.Context, pool *Pool, expected string) (string, error) {
	var (
		user       string
		super      bool
		bypass     bool
		createRole bool
		createDB   bool
		replicate  bool
	)
	err := pool.QueryRow(ctx, `
		SELECT r.rolname, r.rolsuper, r.rolbypassrls,
		       r.rolcreaterole, r.rolcreatedb, r.rolreplication
		  FROM pg_roles r
		 WHERE r.rolname = current_user`).Scan(&user, &super, &bypass, &createRole, &createDB, &replicate)
	if err != nil {
		return "", fmt.Errorf("read runtime role: %w", err)
	}
	if expected != "" && user != expected {
		return user, fmt.Errorf("runtime DSN must connect as %q, got %q", expected, user)
	}
	if super || bypass || createRole || createDB || replicate {
		return user, fmt.Errorf("runtime DSN must use a least-privilege NOBYPASSRLS role; connected as %q (superuser=%t bypassrls=%t createrole=%t createdb=%t replication=%t)", user, super, bypass, createRole, createDB, replicate)
	}
	return user, nil
}
