package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/db"
	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
)

func TestAPIKeyAuthUsesTrustedCallerForCIDRAndUsageStamp(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping API key boundary integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := db.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.MigrateAll(ctx, pool); err != nil {
		t.Fatal(err)
	}

	key, err := GenerateAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	plain, hash := key.Plaintext, key.Hash
	var keyID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO api_keys (name, key_hash, key_prefix, scopes, expires_at, allowed_cidrs)
		 VALUES ($1, $2, $3, $4, now() + interval '1 hour', $5)
		 RETURNING id::text`,
		"boundary-test", hash, key.Prefix, []string{"agent:read"}, []string{"203.0.113.9/32"}).Scan(&keyID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM audit_logs WHERE action='api_key.denied' AND target=$1`, keyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM api_keys WHERE id=$1::uuid`, keyID)
	})

	t.Setenv("VERCEL", "")
	requestip.ConfigureTrustedProxiesWithMode([]string{"10.0.0.0/8"}, "overwrite")
	t.Cleanup(func() { requestip.ConfigureTrustedProxies(nil) })

	called := false
	h := APIKeyAuth(pool, "agent")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	request := func(remote, forwarded string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.RemoteAddr = remote
		r.Header.Set("Authorization", "Bearer "+plain)
		if forwarded != "" {
			r.Header.Set("X-Forwarded-For", forwarded)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	if rec := request("10.0.0.2:443", "203.0.113.9"); rec.Code != http.StatusOK || !called {
		t.Fatalf("trusted caller status=%d called=%v", rec.Code, called)
	}
	var lastUsedIP string
	if err := pool.QueryRow(ctx, `SELECT last_used_ip FROM api_keys WHERE id=$1::uuid`, keyID).Scan(&lastUsedIP); err != nil {
		t.Fatal(err)
	}
	if lastUsedIP != "203.0.113.9" {
		t.Fatalf("last_used_ip=%q, want trusted forwarded caller", lastUsedIP)
	}

	called = false
	if rec := request("10.0.0.2:443", "203.0.113.10"); rec.Code != http.StatusUnauthorized || called {
		t.Fatalf("out-of-CIDR caller status=%d called=%v", rec.Code, called)
	}
	if rec := request("198.51.100.7:443", "203.0.113.9"); rec.Code != http.StatusUnauthorized || called {
		t.Fatalf("untrusted spoof status=%d called=%v", rec.Code, called)
	}
	var denialIP string
	if err := pool.QueryRow(ctx,
		`SELECT ip_address FROM audit_logs
		  WHERE action='api_key.denied' AND target=$1
		  ORDER BY id DESC LIMIT 1`, keyID).Scan(&denialIP); err != nil {
		t.Fatal(err)
	}
	if denialIP != "198.51.100.7" {
		t.Fatalf("denial audit ip=%q, want untrusted socket peer", denialIP)
	}
}
