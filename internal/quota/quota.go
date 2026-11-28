// DONE: PRD 5 (quota:{id}:{month} cached, SUM fallback) / STANDARDS A, B
package quota

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

const (
	keyPrefix = "quota:"
)

// MonthKey is the single source for the monthly quota counter key.
// usage.Record writes what Check reads: a rename here can never split
// them silently again.
func MonthKey(clientID string) string {
	return keyPrefix + clientID + ":" + time.Now().UTC().Format("200601")
}

// MonthExpiry is the absolute expiry for a monthly counter: next month
// start + 1 day grace, so a key always dies shortly after its month.
func MonthExpiry() int64 {
	now := time.Now().UTC()
	return nextMonthStart(now).Add(24 * time.Hour).Unix()
}

type QuotaExceededError struct {
	ResetAt time.Time
	Used    int
	Limit   int
}

// quotaLoads collapses concurrent month-SUM repopulates for one
// (client, month). The Redis key expires monthly; without this the first
// burst after rollover (or an eviction) fires N identical SUMs that also
// race on the repopulating SET. Only the integer is shared; every caller
// still runs its own limit comparison, and a SUM error still denies.
var quotaLoads singleflight.Group

func (e *QuotaExceededError) Error() string {
	return fmt.Sprintf("quota exceeded: used=%d limit=%d reset_at=%s", e.Used, e.Limit, e.ResetAt.Format(time.RFC3339))
}

// Check returns (remaining, resetAt, error). When exceeded, the
// returned error is *QuotaExceededError so handlers can surface the
// resetAt to clients.
//
// Fail-closed on the money side: a corrupt cache value falls back to the
// DB SUM (never treated as zero usage), and a DB failure denies. A
// non-positive limit denies outright — quota math must never grant.
func Check(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, clientID string, limit int) (int, time.Time, error) {
	now := time.Now().UTC()
	rkey := MonthKey(clientID)
	resetAt := nextMonthStart(now)

	if limit <= 0 {
		return 0, resetAt, &QuotaExceededError{ResetAt: resetAt, Used: 0, Limit: limit}
	}

	var used int
	fromCache := false
	var v string
	var gerr error
	if rdb != nil {
		v, gerr = rdb.Get(ctx, rkey).Result()
	} else {
		gerr = redis.Nil
	}
	switch {
	case gerr == nil:
		n, convErr := strconv.Atoi(strings.TrimSpace(v))
		if convErr != nil || n < 0 {
			// Corrupt cache value: never treat as zero usage. Fall
			// through to the DB SUM, same as a miss.
			slog.Warn("quota cache corrupt, refetching from DB", "client_id", clientID, "value", v, "err", convErr)
		} else {
			used, fromCache = n, true
		}
	case errors.Is(gerr, redis.Nil):
		// Normal miss: fall through to the DB SUM below.
		slog.Debug("quota cache miss", "client_id", clientID)
	default:
		slog.Warn("quota cache unavailable, using DB", "client_id", clientID, "err", gerr)
	}
	if !fromCache {
		v, verr, _ := quotaLoads.Do(rkey, func() (any, error) {
			// Detached: one caller hanging up must not fail every
			// request sharing this cold miss. Fail-closed stays:
			// a SUM error still denies every waiter.
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			used, err := sumMonthUsage(dctx, db, clientID)
			if err != nil {
				return 0, err
			}
			if used < 0 {
				used = 0
			}
			// Repopulate with the SAME month-anchored expiry the counter
			// writes use. The old 30s TTL here meant a repopulated key
			// silently became a 30-second key and the next request re-ran
			// the full month SUM.
			ttl := time.Until(nextMonthStart(now).Add(24 * time.Hour))
			if ttl < time.Minute {
				ttl = time.Minute
			}
			if rdb != nil {
				if err := rdb.Set(dctx, rkey, used, ttl).Err(); err != nil {
					slog.Warn("quota cache repopulate", "client_id", clientID, "err", err)
				}
			}
			return used, nil
		})
		if verr != nil {
			slog.Error("quota sum failed, denying", "client_id", clientID, "err", verr)
			return 0, time.Time{}, fmt.Errorf("quota sum: %w", verr)
		}
		used, _ = v.(int)
	}

	remaining := limit - used
	if remaining < 0 {
		remaining = 0
	}
	if used >= limit {
		return 0, resetAt, &QuotaExceededError{ResetAt: resetAt, Used: used, Limit: limit}
	}
	return remaining, resetAt, nil
}

func sumMonthUsage(ctx context.Context, db *pgxpool.Pool, clientID string) (int, error) {
	// Definer path (migration 053): usage is unreadable to app_runtime
	// by policy, so the month total comes from a function that can only
	// ever see this one client's rows.
	var used int
	err := db.QueryRow(ctx, `SELECT private.month_tokens($1::uuid)`, clientID).Scan(&used)
	if err != nil {
		return 0, err
	}
	return used, nil
}

func nextMonthStart(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

// IsExceeded reports whether err is a QuotaExceededError.
func IsExceeded(err error) bool {
	var qe *QuotaExceededError
	return errors.As(err, &qe)
}

// reserveScript atomically adds an estimate only when the result stays
// inside the limit. Returning -1 means the counter is absent or corrupt
// and the caller must repopulate it from the database.
var reserveScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if not v then return {-1, 0} end
local n = tonumber(v)
if not n or n < 0 then return {-1, 0} end
local est = tonumber(ARGV[1])
local lim = tonumber(ARGV[2])
if n + est > lim then return {-2, n} end
return {0, redis.call('INCRBY', KEYS[1], est)}
`)

// adjustScript adds delta (which may be negative) to an existing counter
// and rewrites its month-anchored expiry. It never creates a key and
// never lets the counter go below zero.
var adjustScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if not v then return 0 end
local n = tonumber(v)
if not n then return 0 end
n = n + tonumber(ARGV[1])
if n < 0 then n = 0 end
redis.call('SET', KEYS[1], n, 'EX', tonumber(ARGV[2]))
return n
`)

// commitScript replaces the two-step "refund reservation, then record actual"
// sequence. A missing or corrupt key is initialized to the actual usage; an
// existing key moves from the reservation to the actual amount atomically.
// That makes an eviction/restart between Reserve and completion safe.
var commitScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
local actual = tonumber(ARGV[1])
local reserved = tonumber(ARGV[2])
local ttl = tonumber(ARGV[3])
if actual < 0 then actual = 0 end
if reserved < 0 then reserved = 0 end
if not v then
  redis.call('SET', KEYS[1], actual, 'EX', ttl)
  return actual
end
local n = tonumber(v)
if not n or n < 0 then
  redis.call('SET', KEYS[1], actual, 'EX', ttl)
  return actual
end
n = n + actual - reserved
if n < 0 then n = 0 end
redis.call('SET', KEYS[1], n, 'EX', ttl)
return n
`)

// CommitUsage finalizes one reserved call. It is deliberately the only
// reservation-to-actual transition used by the chat path.
func CommitUsage(ctx context.Context, rdb *redis.Client, clientID string, actual, reserved int) error {
	if rdb == nil {
		return nil
	}
	if actual < 0 {
		actual = 0
	}
	if reserved < 0 {
		reserved = 0
	}
	ttl := time.Until(nextMonthStart(time.Now().UTC()).Add(24 * time.Hour))
	if ttl < time.Minute {
		ttl = time.Minute
	}
	return commitScript.Run(ctx, rdb, []string{MonthKey(clientID)},
		actual, reserved, int64(ttl.Seconds())).Err()
}

// Reserve atomically checks the monthly token budget and adds an estimate
// for the call that is about to run. Check-then-Record allowed N
// concurrent requests to all observe the same "used" value and spend N
// times the remaining budget; the reservation closes that window. The
// estimate is trued-up in Adjust once the provider reports actual usage.
//
// Returns the amount reserved. A *QuotaExceededError means the estimate
// does not fit. A Redis failure degrades to the existing DB-backed Check
// (still fail-closed on a database error) and reserves nothing.
func Reserve(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, clientID string, limit, estimate int) (int, error) {
	if limit <= 0 {
		return 0, &QuotaExceededError{ResetAt: nextMonthStart(time.Now().UTC()), Used: 0, Limit: limit}
	}
	if estimate < 1 {
		estimate = 1
	}
	rkey := MonthKey(clientID)
	if rdb == nil {
		// Test/local wiring only. Production always has Redis; without it
		// there is no atomic reservation, but still deny at/over the DB sum.
		if _, _, cerr := Check(ctx, db, nil, clientID, limit); cerr != nil {
			return 0, cerr
		}
		return 0, nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		res, err := reserveScript.Run(ctx, rdb, []string{rkey}, estimate, limit).Int64Slice()
		if err == nil && len(res) == 2 {
			switch res[0] {
			case 0:
				return estimate, nil
			case -2:
				return 0, &QuotaExceededError{
					ResetAt: nextMonthStart(time.Now().UTC()),
					Used:    int(res[1]),
					Limit:   limit,
				}
			}
		}
		if err != nil {
			// Money paths fail closed. The old non-atomic DB fallback let
			// every concurrent request observe the same total and overspend
			// during a Redis outage.
			return 0, fmt.Errorf("quota reservation unavailable: %w", err)
		}
		// Counter absent/corrupt: repopulate via Check, then retry the
		// atomic reservation once.
		if _, _, cerr := Check(ctx, db, rdb, clientID, limit); cerr != nil {
			return 0, cerr
		}
	}
	return 0, fmt.Errorf("quota reservation unavailable: counter could not be initialized")
}

// Adjust trues the reservation up or down after actual usage is known.
// A negative delta refunds over-reserved tokens; the counter is floored
// at zero. Best-effort: a failed adjustment is corrected by the next
// month's reset and never grants spend.
func Adjust(ctx context.Context, rdb *redis.Client, clientID string, delta int) {
	if rdb == nil || delta == 0 {
		return
	}
	ttl := time.Until(time.Unix(MonthExpiry(), 0))
	if ttl < time.Minute {
		ttl = time.Minute
	}
	if err := adjustScript.Run(ctx, rdb, []string{MonthKey(clientID)}, delta, int64(ttl.Seconds())).Err(); err != nil {
		slog.Warn("quota adjust failed", "client_id", clientID, "err", err)
	}
}
