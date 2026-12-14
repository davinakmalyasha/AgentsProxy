// Package testutil is the shared database fixture for D'Blessing's feature
// packages. Adapted from Centrum's testutil (which hardcodes its own
// schema/user table); per projects/README.md every project writes its
// own testutil over the generic internal/dbtest mechanism.
//
// Every test tenant gets a real cloned schema. That removes the old
// shared-table race entirely: a test no longer DELETEs and re-INSERTs rows
// that another package is using, so the advisory lock is no longer part of
// the feature setup path. LockAndRun remains for callers that still need a
// serialized transaction while migrating a package.
package testutil

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/db"
	"github.com/davinakmalyasha/agents-proxy/internal/dbtest"
	"github.com/davinakmalyasha/agents-proxy/internal/testsafety"
	dblauth "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/auth"
)

// SourceSchema is the production D'Blessing schema every test clone is made
// from. Feature tests must not query it directly; use CloneTenantSchema.
const SourceSchema = "project_dblessing"

// testLockID serialises the few remaining setup paths that still share a
// table. Distinct from the migration lock so tests never wedge a migrate.
const testLockID = 734564

// LockAndRun runs fn inside a transaction holding the shared test lock.
func LockAndRun(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(ctx)
			panic(p)
		}
	}()
	if _, err := tx.Exec(ctx, fmt.Sprintf(`SELECT pg_advisory_xact_lock(%d)`, testLockID)); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

var (
	migrateOnce sync.Once
	migrateErr  error
)

// Migrate applies the embedded migrations once per test binary. Every setup
// calls it; the once keeps the second through Nth test cheap.
func Migrate(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	testsafety.RequireLocal(t)
	migrateOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
		defer cancel()
		migrateErr = db.MigrateAll(ctx, pool)
	})
	if migrateErr != nil {
		t.Fatal(migrateErr)
	}
}

// CloneTenantSchema returns the tenant's shared clone and empties it. The
// schema is created once per test binary, then truncated between tests; this
// keeps per-test data isolation without re-creating every table.
func CloneTenantSchema(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenant string) string {
	t.Helper()
	testsafety.RequireLocal(t)
	schema := dbtest.SharedSchema(t, ctx, pool, SourceSchema, tenant)
	if err := dbtest.ResetSchema(ctx, pool, schema); err != nil {
		t.Fatalf("reset clone %s: %v", schema, err)
	}
	return schema
}

// SchemaPool returns an admin pool whose connections run with search_path
// set to schema. Test SQL can then use unqualified table names and be sure
// it addresses the tenant's clone, never the source schema.
func SchemaPool(t *testing.T, ctx context.Context, dsn, schema string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET search_path TO "+pgx.Identifier{schema}.Sanitize())
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// NewAuth builds the platform auth handler with D'Blessing's provider bound to
// the supplied tenant ids. Feature tests that only need session identity pass
// their own tenant ids; production builds the provider map from package init
// registrations.
func NewAuth(pool *pgxpool.Pool, tenants ...string) *authapi.Auth {
	a := authapi.New(pool, nil, pool)
	if len(tenants) == 0 {
		tenants = []string{"dblessing"}
	}
	for _, tenant := range tenants {
		a.RegisterProvider(tenant, dblauth.New(pool))
	}
	return a
}

// RuntimePool connects as app_runtime so RLS is enforced. The test DSNs are
// admin/trust connections; swapping the user keeps the auth-provider and
// feature tests honest about the production role.
func RuntimePool(t *testing.T, ctx context.Context, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := db.NewPool(ctx, toRuntimeDSN(dsn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func toRuntimeDSN(dsn string) string {
	i := strings.Index(dsn, "://")
	if i < 0 {
		return dsn
	}
	rest := dsn[i+3:]
	at := strings.Index(rest, "@")
	if at < 0 {
		return dsn
	}
	return dsn[:i+3] + "app_runtime" + rest[at:]
}

// Table returns a quoted schema.table reference for test SQL.
func Table(schema, table string) string {
	return dbtest.Table(schema, table)
}

// SeedStaffSession creates a staff user in the tenant's cloned schema and a
// live X-Session-Token session in the platform directory. The generic session
// function takes the tenant explicitly, so the lookup no longer scans every
// project.
func SeedStaffSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema, tenantID, email, role, rawToken string) {
	t.Helper()
	var userID string
	if err := pool.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, password_hash, role, full_name, is_active)
		 VALUES ($1, $2, 'x', $3, 'Matrix Test', true)
		 ON CONFLICT (tenant_id, email)
		 DO UPDATE SET role = EXCLUDED.role, is_active = true
		 RETURNING id::text`, Table(schema, "dblessing_users")),
		tenantID, email, role).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`SELECT private.staff_session_create($1, $2::uuid, $3, now() + interval '1 hour')`,
		tenantID, userID, auth.HashToken(rawToken)); err != nil {
		t.Fatal(err)
	}
}
