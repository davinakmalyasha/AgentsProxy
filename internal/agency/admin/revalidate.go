package admin

import (
	"context"

	"github.com/davinakmalyasha/agents-proxy/internal/agency/revalidate"
)

// bustRevalidate busts frontend cache tags after a mutation has already
// committed. It is synchronous on purpose (revalidate.Bust): on Vercel
// serverless a goroutine may never run once the response is sent, and a
// detached context keeps a client disconnect from losing the bust.
// Failures are logged inside Bust and never fail the mutation.
func (h *Handler) bustRevalidate(ctx context.Context, tags ...string) {
	revalidate.Bust(ctx, h.revalidator, h.logger, tags...)
}
