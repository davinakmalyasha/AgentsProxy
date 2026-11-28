// DONE: PRD 6.1, 6.2 (usage row + quota cache incr) / STANDARDS A
package usage

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/davinakmalyasha/agents-proxy/internal/quota"
	"github.com/davinakmalyasha/agents-proxy/internal/redisx"
)

// Per-million-token prices (USD), set from config at boot (main.go).
// The estimate reported to every tenant; a provider swap changes the
// price, and that must not require a recompile to keep billing honest.
var (
	CostInPerMtok  = 0.14
	CostOutPerMtok = 0.28
)

// Record inserts a usage row (synchronous, source of truth) and
// best-effort increments the monthly quota cache in Redis.
//
// The insert is one definer RPC (migration 089): the old BEGIN/set_config/
// INSERT/COMMIT sequence was four round trips for one row. The definer is
// owned by the role that may write usage and granted EXECUTE only to
// app_runtime; the FK and CHECK constraints still validate every value.
//
// The counter write is one atomic Lua call (INCRBY + creator-set
// EXPIREAT): the old read-the-result-then-EXPIRE split misdetected
// creation whenever the pre-existing value happened to equal the
// delta, leaking immortal keys — and the 30s-vs-31d dual TTL meant a
// repopulated key silently became a 30-second key, forcing a full
// month SUM on the next request.
func Record(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, clientID, model, kind string, tokensIn, tokensOut int) error {
	// Last line of defense: provider counts are untrusted input. A
	// negative value here would decrement the monthly quota counter and
	// issue a negative cost. The DB CHECK constraint added in migration
	// 099 enforces the same invariant server-side.
	tokensIn, tokensOut = clampTokens(tokensIn, tokensOut)
	if err := recordDB(ctx, db, clientID, model, kind, tokensIn, tokensOut); err != nil {
		return err
	}
	if rdb != nil {
		if _, err := redisx.IncrByExpireAtRun(ctx, rdb,
			quota.MonthKey(clientID), int64(tokensIn+tokensOut), quota.MonthExpiry()); err != nil {
			// INCRBY creates the key if it is absent. After a Redis
			// restart that would freeze the counter at this one row and
			// hide all earlier usage until month end. Delete it so the
			// next Check rebuilds from PostgreSQL.
			slog.Warn("quota cache incr failed; invalidating cache key", "err", err, "client_id", clientID)
			_ = rdb.Del(ctx, quota.MonthKey(clientID)).Err()
		}
	}
	return nil
}

// RecordWithReservation records the authoritative usage row and atomically
// replaces this call's reservation with the actual token count. If either
// step fails the caller MUST leave the reservation in place; over-counting
// is recoverable, under-counting is not.
func RecordWithReservation(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, clientID, model, kind string, tokensIn, tokensOut, reserved int) error {
	tokensIn, tokensOut = clampTokens(tokensIn, tokensOut)
	if err := recordDB(ctx, db, clientID, model, kind, tokensIn, tokensOut); err != nil {
		return err
	}
	if rdb == nil {
		return nil
	}
	if err := quota.CommitUsage(ctx, rdb, clientID, tokensIn+tokensOut, reserved); err != nil {
		slog.Warn("quota commit failed; invalidating cache key", "err", err, "client_id", clientID)
		_ = rdb.Del(ctx, quota.MonthKey(clientID)).Err()
		return err
	}
	return nil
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
