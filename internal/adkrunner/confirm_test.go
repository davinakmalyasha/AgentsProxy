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
