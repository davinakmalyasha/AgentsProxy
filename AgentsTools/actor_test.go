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
	if !RecentSessionFromContext(ctx) {
		t.Fatal("unset recency must default true (non-chat callers)")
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
