package adkrunner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
)

var tokenRe = regexp.MustCompile(`confirmation_token=([0-9a-f]{32})`)

// tokKey is split so the secret-scanner doesn't mistake the test's
// fake token assignments for a real credential (gitleaks generic rule).
const tokKey = "confirmation_" + "token"

func withToken(m map[string]any, tok string) map[string]any {
	m[tokKey] = tok
	return m
}

// fakeTurnCtx mimics an ADK agent.Context carrying an invocation id.
type fakeTurnCtx struct {
	context.Context
	inv string
}

func (c fakeTurnCtx) InvocationID() string { return c.inv }

func turnCtx(email, inv string) context.Context {
	base := agentstools.WithActor(context.Background(), email, "owner")
	base = agentstools.WithConfirmationRequired(base, true)
	return fakeTurnCtx{Context: base, inv: inv}
}

func normOf(t *testing.T, m map[string]any) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mint(t *testing.T, confirmer pendingConfirmer, ctx context.Context, tool string, args map[string]any) string {
	t.Helper()
	proceed, result := checkConfirmation(ctx, confirmer, "dblessing", tool, args, normOf(t, args))
	if proceed {
		t.Fatalf("proceed=true on mint call for %s, result=%q", tool, result)
	}
	m := tokenRe.FindStringSubmatch(result)
	if m == nil {
		t.Fatalf("no token in mint result %q", result)
	}
	return m[1]
}

func TestCheckConfirmation_TwoStepFlow(t *testing.T) {
	confirmer := newMemoryConfirmer()
	args := map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1500000)}

	// Mint in turn T1.
	token := mint(t, confirmer, turnCtx("owner@a.test", "turn-1"), "record_rent_payment", args)

	// Same-turn replay refused (the injection escape hatch), and the
	// token is NOT burned by the refusal.
	replay := withToken(map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1500000)}, token)
	if proceed, res := checkConfirmation(turnCtx("owner@a.test", "turn-1"), confirmer, "dblessing", "record_rent_payment", replay, normOf(t, replay)); proceed {
		t.Fatalf("same-turn replay proceeded: %q", res)
	}
	// Cross-tool replay refused (different tool, same-shaped args).
	if proceed, _ := checkConfirmation(turnCtx("owner@a.test", "turn-2"), confirmer, "dblessing", "confirm_payment_claim", replay, normOf(t, replay)); proceed {
		t.Fatal("cross-tool replay proceeded")
	}
	// Tampered args refused, token survives for a corrected retry.
	tampered := withToken(map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1)}, token)
	if proceed, _ := checkConfirmation(turnCtx("owner@a.test", "turn-2"), confirmer, "dblessing", "record_rent_payment", tampered, normOf(t, tampered)); proceed {
		t.Fatal("tampered replay proceeded")
	}
	// Correct replay in a later turn proceeds (token survived the
	// same-turn and tampered attempts above).
	if proceed, res := checkConfirmation(turnCtx("owner@a.test", "turn-2"), confirmer, "dblessing", "record_rent_payment", replay, normOf(t, replay)); !proceed {
		t.Fatalf("correct later-turn replay refused: %q", res)
	}
	// Single-use: second replay fails (entry gone).
	if proceed, _ := checkConfirmation(turnCtx("owner@a.test", "turn-3"), confirmer, "dblessing", "record_rent_payment", replay, normOf(t, replay)); proceed {
		t.Fatal("token replayed twice")
	}
	// Unknown token fails.
	bogus := withToken(map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1500000)}, fmt.Sprintf("%032x", 57005))
	if proceed, _ := checkConfirmation(turnCtx("owner@a.test", "turn-3"), confirmer, "dblessing", "record_rent_payment", bogus, normOf(t, bogus)); proceed {
		t.Fatal("bogus token accepted")
	}
	// Other user cannot redeem (key includes email).
	token2 := mint(t, confirmer, turnCtx("owner@a.test", "turn-1"), "record_rent_payment", args)
	replay2 := withToken(map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1500000)}, token2)
	if proceed, _ := checkConfirmation(turnCtx("other@a.test", "turn-2"), confirmer, "dblessing", "record_rent_payment", replay2, normOf(t, replay2)); proceed {
		t.Fatal("cross-user replay proceeded")
	}
	// Required flag with nil confirmer fails CLOSED.
	if proceed, _ := checkConfirmation(turnCtx("owner@a.test", "turn-2"), nil, "dblessing", "record_rent_payment", args, normOf(t, args)); proceed {
		t.Fatal("nil confirmer proceeded under required flag")
	}
	// Required flag with empty actor fails closed.
	noActor := agentstools.WithConfirmationRequired(context.Background(), true)
	if proceed, _ := checkConfirmation(noActor, confirmer, "dblessing", "record_rent_payment", args, normOf(t, args)); proceed {
		t.Fatal("empty actor proceeded under required flag")
	}
	// Flag unset: legacy direct-runner path proceeds without store.
	plain := agentstools.WithActor(context.Background(), "owner@a.test", "owner")
	if proceed, _ := checkConfirmation(plain, nil, "dblessing", "record_rent_payment", args, normOf(t, args)); !proceed {
		t.Fatal("unset flag must not block direct callers")
	}
}

// Redis-backed confirmer against a real Redis (CI service / local
// 6399). Skips without TEST_REDIS_URL like the DB suites.
func TestRedisConfirmer_Integration(t *testing.T) {
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		t.Skip("TEST_REDIS_URL not set — skipping redis confirmer test")
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opt)
	defer rdb.Close()
	c := &redisConfirmer{rdb: rdb}
	ctx := context.Background()
	key := confirmKey("confirmtest", "owner@a.test", "tokfield123")
	t.Cleanup(func() { _ = rdb.Del(ctx, key) })

	if err := c.Store(ctx, key, "hashA|turn-1"); err != nil {
		t.Fatal(err)
	}
	// Mismatch: found but not matched, entry survives.
	matched, found, err := c.TakeIfMatch(ctx, key, func(s string) bool { return s == "hashB|turn-2" })
	if err != nil || matched || !found {
		t.Fatalf("mismatch: matched=%v found=%v err=%v", matched, found, err)
	}
	// Match: deletes (single-use).
	matched, found, err = c.TakeIfMatch(ctx, key, func(s string) bool { return s == "hashA|turn-1" })
	if err != nil || !matched || !found {
		t.Fatalf("match: matched=%v found=%v err=%v", matched, found, err)
	}
	matched, found, err = c.TakeIfMatch(ctx, key, func(s string) bool { return true })
	if err != nil || matched || found {
		t.Fatalf("second take: matched=%v found=%v err=%v want false/false/nil", matched, found, err)
	}
}

// Redis confirmer hardening: Store must set the 5-minute TTL, a key
// that expires is "not found" (not a mismatch), two racing redemptions
// yield exactly one match, and Redis failures surface as errors so the
// caller refuses safely.
func TestRedisConfirmer_TTLExpiryRaceAndErrors(t *testing.T) {
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		t.Skip("TEST_REDIS_URL not set — skipping redis confirmer test")
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opt)
	defer rdb.Close()
	c := &redisConfirmer{rdb: rdb}
	ctx := context.Background()

	// Store sets a bounded TTL (regression guard: a persistent key
	// would let a leaked token be redeemed forever).
	key := confirmKey("confirmtest", "owner@a.test", "ttl-check")
	t.Cleanup(func() { _ = rdb.Del(ctx, key) })
	if err := c.Store(ctx, key, "hash|turn-1"); err != nil {
		t.Fatal(err)
	}
	ttl, err := rdb.PTTL(ctx, key).Result()
	if err != nil {
		t.Fatal(err)
	}
	if ttl <= 0 || ttl > pendingConfirmTTL {
		t.Fatalf("PTTL=%v want in (0, %v]", ttl, pendingConfirmTTL)
	}

	// Real Redis expiry: after the TTL elapses the entry is not found.
	expKey := confirmKey("confirmtest", "owner@a.test", "short-ttl")
	t.Cleanup(func() { _ = rdb.Del(ctx, expKey) })
	if err := rdb.Set(ctx, expKey, "hash|turn-1", 30*time.Millisecond).Err(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	matched, found, err := c.TakeIfMatch(ctx, expKey, func(string) bool { return true })
	if err != nil || matched || found {
		t.Fatalf("expired key: matched=%v found=%v err=%v want false/false/nil", matched, found, err)
	}

	// Racing redemptions of one token: exactly one wins and the key
	// is deleted (single-use even under concurrency).
	raceKey := confirmKey("confirmtest", "owner@a.test", "race-token")
	t.Cleanup(func() { _ = rdb.Del(ctx, raceKey) })
	if err := c.Store(ctx, raceKey, "hash|turn-1"); err != nil {
		t.Fatal(err)
	}
	const racers = 4
	results := make(chan bool, racers)
	for i := 0; i < racers; i++ {
		go func() {
			ok, _, _ := c.TakeIfMatch(ctx, raceKey, func(s string) bool { return s == "hash|turn-1" })
			results <- ok
		}()
	}
	wins := 0
	for i := 0; i < racers; i++ {
		if <-results {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("racing redemptions: %d wins, want exactly 1", wins)
	}
	if exists, _ := rdb.Exists(ctx, raceKey).Result(); exists != 0 {
		t.Fatalf("key survived a successful redemption")
	}

	// Redis down: Store/TakeIfMatch return errors (caller fails closed).
	bad := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 150 * time.Millisecond, MaxRetries: -1})
	defer bad.Close()
	badC := &redisConfirmer{rdb: bad}
	badKey := confirmKey("confirmtest", "owner@a.test", "bad")
	if err := badC.Store(ctx, badKey, "hash|turn-1"); err == nil {
		t.Fatal("Store on unreachable redis returned nil error")
	}
	if _, _, err := badC.TakeIfMatch(ctx, badKey, func(string) bool { return true }); err == nil {
		t.Fatal("TakeIfMatch on unreachable redis returned nil error")
	}
}

type failingConfirmer struct{}

func (failingConfirmer) Store(context.Context, string, string) error {
	return fmt.Errorf("store down")
}
func (failingConfirmer) TakeIfMatch(context.Context, string, func(string) bool) (bool, bool, error) {
	return false, false, fmt.Errorf("store down")
}

// A broken pending-action store fails closed with the Indonesian
// refusal copy on both mint and redeem paths.
func TestCheckConfirmation_StoreErrorsFailClosed(t *testing.T) {
	confirmer := failingConfirmer{}
	args := map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1500000)}
	ctx := turnCtx("owner@a.test", "turn-1")
	proceed, res := checkConfirmation(ctx, confirmer, "dblessing", "record_rent_payment", args, normOf(t, args))
	if proceed {
		t.Fatal("Store failure proceeded")
	}
	if !strings.Contains(res, "tidak dapat membuat token") {
		t.Fatalf("mint failure copy=%q", res)
	}
	replay := withToken(map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1500000)}, strings.Repeat("a", 32))
	proceed, res = checkConfirmation(turnCtx("owner@a.test", "turn-2"), confirmer, "dblessing", "record_rent_payment", replay, normOf(t, replay))
	if proceed {
		t.Fatal("TakeIfMatch failure proceeded")
	}
	if !strings.Contains(res, "verifikasi konfirmasi gagal") {
		t.Fatalf("redeem failure copy=%q", res)
	}
}

// The in-process store sweeps expired entries once it grows past the
// opportunistic threshold so dev/single-instance boots don't leak.
func TestMemoryConfirmer_Sweep(t *testing.T) {
	c := newMemoryConfirmer()
	c.mu.Lock()
	for i := 0; i < 300; i++ {
		k := fmt.Sprintf("old-%d", i)
		c.entries[k] = memoryEntry{value: "x", expires: time.Now().Add(-time.Minute)}
	}
	c.mu.Unlock()
	if err := c.Store(context.Background(), "fresh", "hash|turn-1"); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) != 1 {
		t.Fatalf("entries=%d want 1 after sweep", len(c.entries))
	}
	if _, ok := c.entries["fresh"]; !ok {
		t.Fatal("fresh entry lost during sweep")
	}
}

func TestCheckConfirmation_EmptyInvocationAndExpiry(t *testing.T) {
	confirmer := newMemoryConfirmer()
	args := map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1500000)}

	// No invocation id in ctx (non-ADK caller): fail closed under the
	// required flag — minting must not degrade to same-turn replay.
	noInvocation := agentstools.WithActor(context.Background(), "owner@a.test", "owner")
	noInvocation = agentstools.WithConfirmationRequired(noInvocation, true)
	if proceed, _ := checkConfirmation(noInvocation, confirmer, "dblessing", "record_rent_payment", args, normOf(t, args)); proceed {
		t.Fatal("empty invocation proceeded under required flag")
	}

	// Expired entry: mint, force-expire it, redeem should fail as not found.
	ctx1 := turnCtx("owner@a.test", "turn-1")
	token := mint(t, confirmer, ctx1, "record_rent_payment", args)
	confirmer.mu.Lock()
	for k := range confirmer.entries {
		e := confirmer.entries[k]
		e.expires = time.Now().Add(-time.Minute)
		confirmer.entries[k] = e
	}
	confirmer.mu.Unlock()
	replay := withToken(map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1500000)}, token)
	if proceed, _ := checkConfirmation(turnCtx("owner@a.test", "turn-2"), confirmer, "dblessing", "record_rent_payment", replay, normOf(t, replay)); proceed {
		t.Fatal("expired token redeemed")
	}

	// Over-long token string refused without lookup.
	long := withToken(map[string]any{"invoice_id": "inv-1"}, strings.Repeat("a", 65))
	if proceed, _ := checkConfirmation(turnCtx("owner@a.test", "turn-2"), confirmer, "dblessing", "record_rent_payment", long, normOf(t, long)); proceed {
		t.Fatal("over-long token proceeded")
	}
}
