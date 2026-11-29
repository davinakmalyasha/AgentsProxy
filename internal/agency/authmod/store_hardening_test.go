package auth

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	platformauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/db"
)

func hardeningDB(t *testing.T) (*db.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping auth store integration test")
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

func TestGoogleClientPasswordIsNotDerivable(t *testing.T) {
	pool, ctx := hardeningDB(t)
	store := NewStore(pool)
	email := fmt.Sprintf("google-only-%d@example.invalid", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE email = $1`, email)
	})
	user, _, err := store.CreateClientUser(ctx, "google-only-test", email, "sub-google-only-test")
	if err != nil {
		t.Fatal(err)
	}
	if user.PasswordLoginEnabled {
		t.Fatal("Google JIT account unexpectedly allows password login")
	}
	found, hash, _, _, err := store.FindForLoginIdentity(ctx, user.Username)
	if err != nil {
		t.Fatal(err)
	}
	if found.PasswordLoginEnabled {
		t.Fatal("password_login_enabled was not read back")
	}
	if SecureCompare("unusable-"+user.Username, hash) {
		t.Fatal("derivable Google placeholder still authenticates")
	}
}

func TestChangePasswordSerializesConcurrentOldPasswordChecks(t *testing.T) {
	pool, ctx := hardeningDB(t)
	store := NewStore(pool)
	email := fmt.Sprintf("password-race-%d@example.invalid", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE email = $1`, email)
	})
	oldHash, err := platformauth.HashPassword("old-password-1")
	if err != nil {
		t.Fatal(err)
	}
	newHashA, err := platformauth.HashPassword("new-password-a1")
	if err != nil {
		t.Fatal(err)
	}
	newHashB, err := platformauth.HashPassword("new-password-b1")
	if err != nil {
		t.Fatal(err)
	}
	var userID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (username, email, password_hash, role)
		 VALUES ($1, $2, $3, 'CLIENT') RETURNING id`,
		fmt.Sprintf("password-race-%d", time.Now().UnixNano()), email, oldHash).Scan(&userID); err != nil {
		t.Fatal(err)
	}

	type result struct {
		hash    string
		version int
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for _, hash := range []string{newHashA, newHashB} {
		wg.Add(1)
		go func(hash string) {
			defer wg.Done()
			<-start
			version, err := store.ChangePassword(ctx, userID, "old-password-1", hash)
			results <- result{hash: hash, version: version, err: err}
		}(hash)
	}
	close(start)
	wg.Wait()
	close(results)

	var winner string
	successes := 0
	for res := range results {
		if res.err == nil {
			successes++
			winner = res.hash
			if res.version != 1 {
				t.Errorf("successful version=%d, want 1", res.version)
			}
			continue
		}
		if res.err != errWrongPassword {
			t.Errorf("concurrent change error=%v, want errWrongPassword", res.err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful changes=%d, want exactly 1", successes)
	}
	var finalHash string
	var version int
	if err := pool.QueryRow(ctx,
		`SELECT password_hash, token_version FROM users WHERE id=$1`, userID).
		Scan(&finalHash, &version); err != nil {
		t.Fatal(err)
	}
	if finalHash != winner || version != 1 {
		t.Fatalf("final password/version do not match the single winner")
	}
}

func TestSignupSecretIsRequiredAndInsertOnly(t *testing.T) {
	pool, ctx := hardeningDB(t)
	store := NewStore(pool)
	email := fmt.Sprintf("signup-secret-%d@example.invalid", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM signup_requests WHERE email = $1`, email)
	})
	secret := "signup-secret-test-value"
	id, err := store.CreateSignup(ctx, "signup-secret-test", email,
		"$2a$10$not-a-real-password-hash", HashOTPCode("123456"),
		HashSignupSecret(secret), OTPTTL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSignup(ctx, "attacker-name", email,
		"$2a$10$attacker", HashOTPCode("999999"),
		HashSignupSecret("attacker-secret"), OTPTTL); err != errSignupPending {
		t.Fatalf("second signup = %v, want errSignupPending", err)
	}
	if _, err := store.ResendSignup(ctx, id, "wrong", HashOTPCode("654321"), OTPTTL); err == nil {
		t.Fatal("resend accepted the wrong signup secret")
	}
	if _, _, ok, _, err := store.VerifySignup(ctx, id, "wrong", "123456"); err == nil || ok {
		t.Fatal("verify accepted the wrong signup secret")
	}
	if _, _, ok, _, err := store.VerifySignup(ctx, id, secret, "123456"); err != nil || !ok {
		t.Fatalf("valid signup failed: ok=%v err=%v", ok, err)
	}
}
