// DONE: PRD 6.1, 6.2 (usage ledger + durable quota finalization) / STANDARDS A
package usage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/davinakmalyasha/agents-proxy/internal/quota"
)

// ErrUsageUnknown means the provider returned no authoritative token counts.
// The caller must leave the durable reservation active rather than record $0
// or release an estimate for a call that may already have spent tokens.
var ErrUsageUnknown = errors.New("provider usage is unknown")

// Per-million-token prices (USD), set from config at boot (main.go).
// The estimate reported to every tenant; a provider swap changes the
// price, and that must not require a recompile to keep billing honest.
var (
	CostInPerMtok  = 0.07
	CostOutPerMtok = 0.28
)

// Record appends usage for a deliberately non-reserved caller. The row remains
// authoritative; Redis is rebuilt from the complete PostgreSQL monthly
// aggregate after the insert and is never incremented from a one-row seed.
func Record(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, clientID, model, kind string, tokensIn, tokensOut int) error {
	tokensIn, tokensOut = clampTokens(tokensIn, tokensOut)
	if err := recordDB(ctx, db, clientID, model, kind, tokensIn, tokensOut); err != nil {
		return err
	}
	// Cache rebuild failure cannot turn a committed usage row into a failed
	// metering call (which could invite a duplicate retry).
	quota.RefreshCache(ctx, db, rdb, clientID, time.Now())
	return nil
}

// RecordWithReservation finalizes one reserved provider call. The usage INSERT
// and active->committed reservation transition happen in one PostgreSQL RPC.
// A Redis failure is only a cache failure and never deletes/refunds another
// request's durable reservation.
func RecordWithReservation(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, res quota.Reservation, model, kind string, tokensIn, tokensOut int) error {
	tokensIn, tokensOut = clampTokens(tokensIn, tokensOut)
	if tokensIn == 0 && tokensOut == 0 {
		return ErrUsageUnknown
	}
	return quota.CommitReservation(ctx, db, rdb, res, model, kind,
		tokensIn, tokensOut, EstimateCost(tokensIn, tokensOut))
}

func recordDB(ctx context.Context, db *pgxpool.Pool, clientID, model, kind string, tokensIn, tokensOut int) error {
	costUSD := EstimateCost(tokensIn, tokensOut)
	if _, err := db.Exec(ctx,
		`SELECT private.record_usage($1::uuid, $2, $3, $4, $5, $6)`,
		clientID, tokensIn, tokensOut, costUSD, model, kind,
	); err != nil {
		return fmt.Errorf("insert usage: %w", err)
	}
	return nil
}

func clampTokens(in, out int) (int, int) {
	if in < 0 {
		in = 0
	}
	if out < 0 {
		out = 0
	}
	return in, out
}

// EstimateCost applies the configured per-million-token price.
// Documented as an estimate, not the provider bill. Shared with the
// /chat door, which reports the same figure back to the caller: one
// formula, one place to update when pricing changes.
func EstimateCost(in, out int) float64 {
	return float64(in)/1e6*CostInPerMtok + float64(out)/1e6*CostOutPerMtok
}
