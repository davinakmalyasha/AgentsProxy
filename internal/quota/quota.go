// DONE: PRD 5 (durable quota reservations) / STANDARDS A, B
package quota

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

const (
	keyPrefix    = "quota:"
	cacheTimeout = 250 * time.Millisecond
)

var (
	ErrReservationNotFound      = errors.New("quota reservation not found")
	ErrReservationScopeMismatch = errors.New("quota reservation scope mismatch")
	ErrReservationReleased      = errors.New("quota reservation already released")
	ErrReservationCommitted     = errors.New("quota reservation already committed")
	ErrReservationConflict      = errors.New("quota reservation reused with different data")
)

// Reservation is the durable handle for one provider call. Client and month
// are captured at admission and are the only scope accepted by Release/Commit.
type Reservation struct {
	RequestID    uuid.UUID
	ClientID     string
	BillingMonth time.Time
	Limit        int
	Estimate     int
}

// MonthStart returns the first instant of the UTC billing month containing now.
func MonthStart(now time.Time) time.Time {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// MonthKey is the current month's rebuildable Redis snapshot key.
func MonthKey(clientID string) string {
	return MonthKeyAt(clientID, time.Now())
}

// MonthKeyAt names the snapshot for an explicit UTC billing month.
func MonthKeyAt(clientID string, month time.Time) string {
	return keyPrefix + clientID + ":" + MonthStart(month).Format("200601")
}

// MonthExpiry is the absolute expiry for the current monthly snapshot.
func MonthExpiry() int64 {
	return MonthExpiryAt(time.Now())
}

// MonthExpiryAt keeps a snapshot through the end of its billing month plus one
// day of grace. It never computes expiry from the finalization wall clock.
func MonthExpiryAt(month time.Time) int64 {
	return nextMonthStart(MonthStart(month)).Add(24 * time.Hour).Unix()
}

func nextMonthStart(now time.Time) time.Time {
	now = now.UTC()
	return time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

type QuotaExceededError struct {
	ResetAt time.Time
	Used    int64
	Limit   int
}

func (e *QuotaExceededError) Error() string {
	return fmt.Sprintf("quota exceeded: used=%d limit=%d reset_at=%s", e.Used, e.Limit, e.ResetAt.Format(time.RFC3339))
}

// quotaLoads collapses concurrent cache rebuilds for one (client, month).
// Admission never relies on this group or on Redis: Reserve always reads and
// writes the PostgreSQL ledger under its client/month lock.
var quotaLoads singleflight.Group

// IsExceeded reports whether err is a QuotaExceededError.
func IsExceeded(err error) bool {
	var qe *QuotaExceededError
	return errors.As(err, &qe)
}

// Check returns (remaining, resetAt, error) for the current UTC month. Redis
// may satisfy this observational read, but a hit is only a cached snapshot;
// Reserve is the authoritative, atomic admission decision. Cache corruption or
// an outage falls back to PostgreSQL, and a DB failure denies.
func Check(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, clientID string, limit int) (int, time.Time, error) {
	return CheckAt(ctx, db, rdb, clientID, limit, time.Now())
}

// CheckAt makes month-boundary behavior deterministic for callers and tests.
func CheckAt(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, clientID string, limit int, now time.Time) (int, time.Time, error) {
	now = now.UTC()
	month := MonthStart(now)
	resetAt := nextMonthStart(now)
	if limit <= 0 {
		return 0, resetAt, &QuotaExceededError{ResetAt: resetAt, Used: 0, Limit: limit}
	}

	var used int64
	fromCache := false
	if rdb != nil {
		cacheCtx, cancel := context.WithTimeout(ctx, cacheTimeout)
		v, err := rdb.Get(cacheCtx, MonthKeyAt(clientID, month)).Result()
		cancel()
		switch {
		case err == nil:
			n, convErr := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if convErr != nil || n < 0 {
				slog.Warn("quota cache corrupt, refetching from DB", "client_id", clientID, "value", v, "err", convErr)
			} else {
				used, fromCache = n, true
			}
		case errors.Is(err, redis.Nil):
			slog.Debug("quota cache miss", "client_id", clientID)
		default:
			slog.Warn("quota cache unavailable, using DB", "client_id", clientID, "err", err)
		}
	}
	if !fromCache {
		v, err, _ := quotaLoads.Do(MonthKeyAt(clientID, month), func() (any, error) {
			// Detached: one caller hanging up must not fail every request
			// sharing a cold miss. A SUM error still denies every waiter.
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			total, err := UsageForMonth(dctx, db, clientID, month)
			if err != nil {
				return 0, err
			}
			setCachedUsage(dctx, rdb, clientID, month, total)
			return total, nil
		})
		if err != nil {
			slog.Error("quota sum failed, denying", "client_id", clientID, "err", err)
			return 0, time.Time{}, fmt.Errorf("quota sum: %w", err)
		}
		used, _ = v.(int64)
	}

	remaining := int64(limit) - used
	if remaining < 0 {
		remaining = 0
	}
	if used >= int64(limit) {
		return 0, resetAt, &QuotaExceededError{ResetAt: resetAt, Used: used, Limit: limit}
	}
	return int(remaining), resetAt, nil
}

// UsageForMonth reads the authoritative committed + active aggregate.
func UsageForMonth(ctx context.Context, db *pgxpool.Pool, clientID string, month time.Time) (int64, error) {
	if db == nil {
		return 0, errors.New("quota database is required")
	}
	var used int64
	if err := db.QueryRow(ctx,
		`SELECT private.quota_month_usage($1::uuid, $2::date)`,
		clientID, MonthStart(month)).Scan(&used); err != nil {
		return 0, err
	}
	if used < 0 {
		used = 0
	}
	return used, nil
}

// RefreshCache rebuilds one snapshot from PostgreSQL. Cache failure is never a
// metering failure: the ledger has already committed and remains authoritative.
func RefreshCache(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, clientID string, month time.Time) {
	if rdb == nil {
		return
	}
	used, err := UsageForMonth(ctx, db, clientID, month)
	if err != nil {
		slog.Warn("quota cache rebuild failed", "client_id", clientID, "err", err)
		return
	}
	setCachedUsage(ctx, rdb, clientID, month, used)
}

func setCachedUsage(ctx context.Context, rdb *redis.Client, clientID string, month time.Time, used int64) {
	if rdb == nil {
		return
	}
	ttl := time.Until(time.Unix(MonthExpiryAt(month), 0))
	if ttl < time.Minute {
		ttl = time.Minute
	}
	cacheCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheTimeout)
	defer cancel()
	if err := rdb.Set(cacheCtx, MonthKeyAt(clientID, month), used, ttl).Err(); err != nil {
		slog.Warn("quota cache write failed; ledger remains authoritative", "client_id", clientID, "err", err)
	}
}

// Reserve persists a conservative estimate before provider dispatch. Redis is
// not consulted for admission, so an outage cannot reinitialize a partial
// aggregate or allow concurrent overspend.
func Reserve(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, clientID string, limit, estimate int) (Reservation, error) {
	return ReserveAt(ctx, db, rdb, uuid.New(), clientID, limit, estimate, time.Now())
}

// ReserveAt binds an explicit request UUID and UTC month. It is primarily used
// by retry/idempotency tests and month-boundary tests.
func ReserveAt(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, requestID uuid.UUID, clientID string, limit, estimate int, now time.Time) (Reservation, error) {
	now = now.UTC()
	if limit <= 0 {
		return Reservation{}, &QuotaExceededError{ResetAt: nextMonthStart(now), Used: 0, Limit: limit}
	}
	if estimate < 1 {
		estimate = 1
	}
	if estimate > math.MaxInt32 {
		return Reservation{}, errors.New("quota estimate exceeds supported token range")
	}
	res := Reservation{
		RequestID: requestID, ClientID: clientID, BillingMonth: MonthStart(now),
		Limit: limit, Estimate: estimate,
	}
	if err := res.validate(); err != nil {
		return Reservation{}, err
	}
	if db == nil {
		return Reservation{}, errors.New("quota database is required")
	}

	var outcome string
	var used int64
	err := db.QueryRow(ctx, `SELECT outcome, used FROM private.reserve_quota($1::uuid, $2::uuid, $3::date, $4::integer, $5::bigint)`,
		res.RequestID, res.ClientID, res.BillingMonth, res.Limit, res.Estimate).Scan(&outcome, &used)
	if err != nil {
		return Reservation{}, fmt.Errorf("quota reserve: %w", err)
	}
	setCachedUsage(ctx, rdb, res.ClientID, res.BillingMonth, used)
	switch outcome {
	case "reserved", "reserved_existing":
		return res, nil
	case "exceeded":
		return Reservation{}, &QuotaExceededError{ResetAt: nextMonthStart(now), Used: used, Limit: limit}
	case "committed":
		return Reservation{}, ErrReservationCommitted
	case "released":
		return Reservation{}, ErrReservationReleased
	case "scope_mismatch":
		return Reservation{}, ErrReservationScopeMismatch
	case "conflict":
		return Reservation{}, ErrReservationConflict
	default:
		return Reservation{}, fmt.Errorf("quota reserve: unexpected outcome %q", outcome)
	}
}

// Release closes a reservation only when provider spend is known not to have
// happened. It is idempotent for an already-released request.
func (r Reservation) Release(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client) error {
	if err := r.validate(); err != nil {
		return err
	}
	if db == nil {
		return errors.New("quota database is required")
	}
	var outcome string
	var used int64
	if err := db.QueryRow(ctx, `SELECT outcome, used FROM private.release_quota($1::uuid, $2::uuid, $3::date)`,
		r.RequestID, r.ClientID, r.BillingMonth).Scan(&outcome, &used); err != nil {
		return fmt.Errorf("quota release: %w", err)
	}
	setCachedUsage(ctx, rdb, r.ClientID, r.BillingMonth, used)
	if outcome == "released" {
		return nil
	}
	if outcome == "committed" {
		return ErrReservationCommitted
	}
	return reservationOutcomeError(outcome)
}

// CommitReservation atomically inserts the authoritative usage row and closes
// the active reservation. The usage row is dated in the reservation's billing
// month, so a late finalization/refund can never mutate the new month.
//
// Callers with interrupted or unknown usage must NOT call this function; they
// leave the reservation active, which conservatively retains the full estimate.
func CommitReservation(ctx context.Context, db *pgxpool.Pool, rdb *redis.Client, res Reservation, model, kind string, tokensIn, tokensOut int, costUSD float64) error {
	if err := res.validate(); err != nil {
		return err
	}
	if tokensIn < 0 || tokensOut < 0 || tokensIn > math.MaxInt32 || tokensOut > math.MaxInt32 {
		return errors.New("quota commit: token counts must be non-negative int32 values")
	}
	if costUSD < 0 || math.IsNaN(costUSD) || math.IsInf(costUSD, 0) {
		return errors.New("quota commit: invalid usage cost")
	}
	if db == nil {
		return errors.New("quota database is required")
	}
	var outcome string
	var used int64
	if err := db.QueryRow(ctx, `SELECT outcome, used FROM private.commit_quota($1::uuid, $2::uuid, $3::date, $4::integer, $5::integer, $6::double precision, $7, $8)`,
		res.RequestID, res.ClientID, res.BillingMonth, tokensIn, tokensOut, costUSD, model, kind).Scan(&outcome, &used); err != nil {
		return fmt.Errorf("quota commit: %w", err)
	}
	setCachedUsage(ctx, rdb, res.ClientID, res.BillingMonth, used)
	return reservationOutcomeError(outcome)
}

func reservationOutcomeError(outcome string) error {
	switch outcome {
	case "committed":
		return nil
	case "released":
		return ErrReservationReleased
	case "not_found":
		return ErrReservationNotFound
	case "scope_mismatch":
		return ErrReservationScopeMismatch
	case "conflict":
		return ErrReservationConflict
	default:
		return fmt.Errorf("quota reservation: unexpected outcome %q", outcome)
	}
}

func (r Reservation) validate() error {
	if r.RequestID == uuid.Nil {
		return errors.New("quota reservation request UUID is required")
	}
	if strings.TrimSpace(r.ClientID) == "" {
		return errors.New("quota reservation client is required")
	}
	_, offset := r.BillingMonth.Zone()
	if r.BillingMonth.IsZero() || offset != 0 || !r.BillingMonth.Equal(MonthStart(r.BillingMonth)) {
		return errors.New("quota reservation month must be a UTC month start")
	}
	if r.Limit <= 0 || r.Estimate <= 0 {
		return errors.New("quota reservation limit and estimate must be positive")
	}
	return nil
}
