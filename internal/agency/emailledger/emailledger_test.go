package emailledger

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/db"
)

func TestPayloadHash_Normalization(t *testing.T) {
	base := PayloadHash("client@example.com", "Progress", "<p>hi</p>")
	if got := PayloadHash("  Client@Example.COM ", " Progress ", " <p>hi</p> "); got != base {
		t.Errorf("normalized hash differs: %s vs %s", got, base)
	}
	if got := PayloadHash("client@example.com", "Other", "<p>hi</p>"); got == base {
		t.Error("different subject must hash differently")
	}
	if got := PayloadHash("client@example.com", "Progress", "<p>bye</p>"); got == base {
		t.Error("different html must hash differently")
	}
	if got := PayloadHash("other@example.com", "Progress", "<p>hi</p>"); got == base {
		t.Error("different recipient must hash differently")
	}
	// NUL separators: shifted fields must not collide.
	if PayloadHash("ab", "c", "") == PayloadHash("a", "bc", "") {
		t.Error("field-boundary shift collided")
	}
}

func TestKeyHashAndValidation(t *testing.T) {
	if KeyHash("order-123") != KeyHash("  order-123 ") {
		t.Error("KeyHash must trim")
	}
	if KeyHash("order-123") == KeyHash("order-124") {
		t.Error("different keys must hash differently")
	}
	if strings.Contains(KeyHash("order-123"), "order-123") {
		t.Error("hash must not contain the raw key")
	}
	cases := []struct {
		key  string
		want bool
	}{
		{"short", false},
		{"1234567", false},
		{"12345678", true},
		{strings.Repeat("a", 128), true},
		{strings.Repeat("a", 129), false},
		{"  12345678  ", true},
		{"", false},
	}
	for _, tc := range cases {
		if got := ValidIdempotencyKey(tc.key); got != tc.want {
			t.Errorf("ValidIdempotencyKey(%q)=%v want %v", tc.key, got, tc.want)
		}
	}
}

func TestRandomKeyHash_Unique(t *testing.T) {
	a, err := RandomKeyHash()
	if err != nil {
		t.Fatal(err)
	}
	b, err := RandomKeyHash()
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Error("random key hashes must differ")
	}
	if len(a) != 64 {
		t.Errorf("random key hash len=%d want 64 hex", len(a))
	}
}

// DB-backed lifecycle test, following the agent store harness pattern
// (TEST_DATABASE_* + MigrateAll; skipped without a test DB). Pins the
// PG Reserve/Mark contract: pending -> in-progress, sent -> duplicate,
// different payload -> conflict, failed/stale -> reclaim, cap counts
// only sent rows and never blocks a duplicate replay.
func TestPGReserve_IdempotencyAndCapLifecycle(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping emailledger PG test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	pool, err := db.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.MigrateAll(ctx, pool); err != nil {
		t.Fatal(err)
	}

	marker := fmt.Sprintf("ledger-test-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		_, _ = pool.Exec(cctx, `DELETE FROM mcp_email_sends WHERE api_key_id LIKE $1`, marker+"%")
	})
	ledger := &PG{Pool: pool}
	payload := PayloadHash("client@example.com", "Progress", "<p>hi</p>")
	req := func(apiKeyID, idem string) Request {
		return Request{
			APIKeyID:    apiKeyID,
			KeyHash:     KeyHash(idem),
			PayloadHash: payload,
			Recipient:   "client@example.com",
		}
	}

	// A: reserve -> in-progress (young pending) -> sent -> duplicate,
	// and different payload under the same key conflicts.
	keyA := marker + "-a"
	res, err := ledger.Reserve(ctx, req(keyA, "alpha-key-001"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeReserved || res.ID == 0 {
		t.Fatalf("first reserve=%v id=%d want reserved with id", res.Outcome, res.ID)
	}
	firstID := res.ID
	res, err = ledger.Reserve(ctx, req(keyA, "alpha-key-001"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeInProgress {
		t.Fatalf("young pending replay=%v want in_progress", res.Outcome)
	}
	if err := ledger.Mark(ctx, firstID, StatusSent); err != nil {
		t.Fatal(err)
	}
	res, err = ledger.Reserve(ctx, req(keyA, "alpha-key-001"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeDuplicate || res.Recipient != "client@example.com" {
		t.Fatalf("sent replay=%v recipient=%q want duplicate with original recipient", res.Outcome, res.Recipient)
	}
	conflictReq := req(keyA, "alpha-key-001")
	conflictReq.PayloadHash = PayloadHash("client@example.com", "Other", "<p>hi</p>")
	res, err = ledger.Reserve(ctx, conflictReq)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeConflict {
		t.Fatalf("different payload=%v want conflict", res.Outcome)
	}

	// B: failed rows are reclaimable.
	keyB := marker + "-b"
	res, err = ledger.Reserve(ctx, req(keyB, "bravo-key-001"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Mark(ctx, res.ID, StatusFailed); err != nil {
		t.Fatal(err)
	}
	res2, err := ledger.Reserve(ctx, req(keyB, "bravo-key-001"))
	if err != nil {
		t.Fatal(err)
	}
	if res2.Outcome != OutcomeReserved || res2.ID != res.ID {
		t.Fatalf("failed reclaim=%v id=%d want reserved same id %d", res2.Outcome, res2.ID, res.ID)
	}

	// C: stale pending (>2min) is reclaimable.
	keyC := marker + "-c"
	res, err = ledger.Reserve(ctx, req(keyC, "charlie-key-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE mcp_email_sends SET created_at = now() - interval '3 minutes' WHERE id = $1`, res.ID); err != nil {
		t.Fatal(err)
	}
	res2, err = ledger.Reserve(ctx, req(keyC, "charlie-key-1"))
	if err != nil {
		t.Fatal(err)
	}
	if res2.Outcome != OutcomeReserved || res2.ID != res.ID {
		t.Fatalf("stale reclaim=%v id=%d want reserved same id %d", res2.Outcome, res2.ID, res.ID)
	}

	// D: cap=1 counts sent rows for the key; a fresh key is blocked
	// once the budget is spent, but the duplicate replay still passes.
	keyD := marker + "-d"
	capped := req(keyD, "delta-key-001")
	capped.DailyCap = 1
	res, err = ledger.Reserve(ctx, capped)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeReserved {
		t.Fatalf("cap first reserve=%v want reserved", res.Outcome)
	}
	if err := ledger.Mark(ctx, res.ID, StatusSent); err != nil {
		t.Fatal(err)
	}
	blocked := req(keyD, "delta-key-002")
	blocked.DailyCap = 1
	res, err = ledger.Reserve(ctx, blocked)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeCapExceeded {
		t.Fatalf("over-cap reserve=%v want cap_exceeded", res.Outcome)
	}
	res, err = ledger.Reserve(ctx, capped)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeDuplicate {
		t.Fatalf("duplicate under full cap=%v want duplicate (cap gates new sends only)", res.Outcome)
	}
}
