package admin

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/db"
)

// adminTestDB returns a migrated agency database for integration tests. It
// skips when no test DSN is configured, matching the auth store tests.
func adminTestDB(t *testing.T) (*db.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping admin store integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	pool, err := db.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.MigrateAll(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool, ctx
}
