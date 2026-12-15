package agentstools

import (
	"context"
	"testing"
)

func TestActorAndRecencyContext(t *testing.T) {
	ctx := context.Background()
	if _, _, ok := ActorFromContext(ctx); ok {
		t.Fatal("unset actor reported present")
	}
	if RecentSessionFromContext(ctx) {
		t.Fatal("unset recency must default FALSE (fail-closed: no session boundary = read-only tools)")
	}
	if ConfirmationRequiredFromContext(ctx) {
		t.Fatal("unset confirmation must default false (opt-in per chat turn)")
	}
	if !ConfirmationRequiredFromContext(WithConfirmationRequired(ctx, true)) {
		t.Fatal("confirmation flag roundtrip failed")
	}
	ctx = WithActor(ctx, "owner@a.test", "owner")
	ctx = WithRecentSession(ctx, false)
	email, role, ok := ActorFromContext(ctx)
	if !ok || email != "owner@a.test" || role != "owner" {
		t.Fatalf("actor=%q/%q ok=%v", email, role, ok)
	}
	if RecentSessionFromContext(ctx) {
		t.Fatal("explicit stale session must read false")
	}
}
