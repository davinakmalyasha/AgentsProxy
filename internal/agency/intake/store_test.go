package intake

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/db"
)

func strPtr(s string) *string { return &s }

func TestLeadPayloadHashStability(t *testing.T) {
	base := CreateLeadRequest{
		Name: "Davin", Whatsapp: "+6281234567890",
		BusinessName: strPtr("Davin Studio"), Message: strPtr("Need a site"),
	}
	trimmed := CreateLeadRequest{
		Name: "  Davin  ", Whatsapp: "  +6281234567890 ",
		BusinessName: strPtr(" Davin Studio "), Message: strPtr(" Need a site "),
	}
	if leadPayloadHash(base) != leadPayloadHash(trimmed) {
		t.Error("trimmed fields must hash identically")
	}
	changed := base
	changed.Message = strPtr("Need a shop")
	if leadPayloadHash(changed) == leadPayloadHash(base) {
		t.Error("different message must hash differently")
	}
	// Nil and empty optional fields fingerprint identically.
	nilBiz := CreateLeadRequest{Name: base.Name, Whatsapp: base.Whatsapp, Message: base.Message}
	emptyStrBiz := CreateLeadRequest{Name: base.Name, Whatsapp: base.Whatsapp, BusinessName: strPtr(""), Message: base.Message}
	if leadPayloadHash(nilBiz) != leadPayloadHash(emptyStrBiz) {
		t.Error("nil and empty business must hash identically")
	}
	// NUL separators: shifted fields must not collide.
	if leadPayloadHash(CreateLeadRequest{Name: "ab", Whatsapp: "c"}) ==
		leadPayloadHash(CreateLeadRequest{Name: "a", Whatsapp: "bc"}) {
		t.Error("field-boundary shift collided")
	}
	if got := leadPayloadHash(base); len(got) != 64 {
		t.Errorf("payload hash len=%d want 64 hex", len(got))
	}
}

func TestLeadKeyHash(t *testing.T) {
	if leadKeyHash("order-123") != leadKeyHash("  order-123 ") {
		t.Error("leadKeyHash must trim")
	}
	if leadKeyHash("order-123") == leadKeyHash("order-124") {
		t.Error("different keys must hash differently")
	}
	if strings.Contains(leadKeyHash("order-123"), "order-123") {
		t.Error("hash must not contain the raw key")
	}
}

// DB-backed lifecycle test, modeled on emailledger's PG test
// (TEST_DATABASE_* + MigrateAll; skipped without a test DB). Pins the
// CreateLead idempotency contract: insert stores both hashes, replay
// with same key+payload returns the same lead IsDuplicate, same key with
// a different payload conflicts, and no-key submissions always insert.
func TestPGCreateLead_IdempotencyLifecycle(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping intake PG test")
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

	marker := fmt.Sprintf("+628%09d", time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		_, _ = pool.Exec(cctx, `DELETE FROM leads WHERE whatsapp = $1`, marker)
	})
	store := NewStore(pool)
	key := fmt.Sprintf("lead-test-%d", time.Now().UnixNano())
	req := CreateLeadRequest{
		Name: "Davin", Whatsapp: marker,
		BusinessName: strPtr("Davin Studio"), Message: strPtr("Need a site"),
	}

	first, err := store.CreateLead(ctx, req, key)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == 0 || first.IsDuplicate {
		t.Fatalf("first insert id=%d dup=%v want fresh lead", first.ID, first.IsDuplicate)
	}

	replay, err := store.CreateLead(ctx, req, key)
	if err != nil {
		t.Fatal(err)
	}
	if replay.ID != first.ID || !replay.IsDuplicate {
		t.Fatalf("replay id=%d dup=%v want same id %d duplicate", replay.ID, replay.IsDuplicate, first.ID)
	}

	conflictReq := req
	conflictReq.Message = strPtr("Need a shop instead")
	if _, err := store.CreateLead(ctx, conflictReq, key); !errors.Is(err, ErrLeadIdempotencyConflict) {
		t.Fatalf("different payload err=%v want ErrLeadIdempotencyConflict", err)
	}

	// Legacy no-key submissions always insert, even with identical payloads.
	a, err := store.CreateLead(ctx, req, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.CreateLead(ctx, req, "")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == 0 || b.ID == 0 || a.ID == b.ID || a.IsDuplicate || b.IsDuplicate {
		t.Fatalf("no-key inserts ids=%d/%d dup=%v/%v want two fresh leads", a.ID, b.ID, a.IsDuplicate, b.IsDuplicate)
	}
}
