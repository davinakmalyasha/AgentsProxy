package api

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/davinakmalyasha/agents-proxy/internal/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/db"
	"github.com/davinakmalyasha/agents-proxy/internal/redisx"
	"github.com/davinakmalyasha/agents-proxy/internal/testsafety"
)

const (
	quotaChatTenant = "quota-chat-alpha"
	quotaChatToken  = "quota-chat-token"
)

type quotaChatHarness struct {
	pool  *pgxpool.Pool
	redis *redis.Client
}

// setupQuotaChatHarness is intentionally independent of the broad API fixture:
// these tests need one registry row, PostgreSQL, and Redis, not project schemas
// or the auth/agency routers. Cleanup touches only this test's tenant.
func setupQuotaChatHarness(t *testing.T) *quotaChatHarness {
	t.Helper()
	testsafety.RequireLocal(t)
	dsn := os.Getenv("TEST_DATABASE_URL")
	rurl := os.Getenv("TEST_REDIS_URL")
	if dsn == "" || rurl == "" {
		t.Skip("TEST_DATABASE_URL / TEST_REDIS_URL not set — skipping chat quota integration test")
	}
	adminDSN := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if adminDSN == "" {
		adminDSN = dsn
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	migPool, err := db.NewPool(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, migPool); err != nil {
		migPool.Close()
		t.Fatal(err)
	}
	migPool.Close()
	pool, err := db.NewPool(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	rdb, err := redisx.NewClient(ctx, rurl)
	if err != nil {
		pool.Close()
		t.Fatal(err)
	}
	h := &quotaChatHarness{pool: pool, redis: rdb}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer ccancel()
		_, _ = pool.Exec(cctx, `DELETE FROM public.clients WHERE tenant_id=$1`, quotaChatTenant)
		pool.Close()
		rdb.Close()
	})
	if _, err := pool.Exec(ctx, `DELETE FROM public.clients WHERE tenant_id=$1`, quotaChatTenant); err != nil {
		t.Fatal(err)
	}
	if err := rdb.Del(ctx, "ck:"+auth.HashToken(quotaChatToken)).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.clients (name, tenant_id, token_hash, monthly_quota_tokens, status)
		VALUES ('quota chat', $1, $2, 100000, 'active')`, quotaChatTenant, auth.HashToken(quotaChatToken)); err != nil {
		t.Fatal(err)
	}
	return h
}
