package quota

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestMonthAnchoringUsesExplicitUTCMonth(t *testing.T) {
	jan := time.Date(2026, 1, 31, 23, 59, 59, 0, time.FixedZone("WIB", 7*60*60))
	month := MonthStart(jan)
	if got, want := month.Format(time.RFC3339), "2026-01-01T00:00:00Z"; got != want {
		t.Fatalf("month=%s want %s", got, want)
	}
	if got, want := MonthKeyAt("client", jan), "quota:client:202601"; got != want {
		t.Fatalf("key=%q want %q", got, want)
	}
	if got, want := time.Unix(MonthExpiryAt(month), 0).UTC().Format(time.RFC3339), "2026-02-02T00:00:00Z"; got != want {
		t.Fatalf("expiry=%s want %s", got, want)
	}
	if MonthKeyAt("client", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)) == MonthKeyAt("client", month) {
		t.Fatal("adjacent months share a cache key")
	}
}

func TestReserveConcurrentAdmissionAndEvictionRebuild(t *testing.T) {
	ctx, pool, rdb, clientID := setup(t)
	now := time.Now().UTC()
	const callers = 12
	const estimate = 300
	start := make(chan struct{})
	type result struct {
		res Reservation
		err error
	}
	results := make(chan result, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, estimate, now)
			results <- result{res: res, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	var reserved []Reservation
	exceeded := 0
	for got := range results {
		if got.err == nil {
			reserved = append(reserved, got.res)
			continue
		}
		if !IsExceeded(got.err) {
			t.Fatalf("reserve error=%v", got.err)
		}
		exceeded++
	}
	if len(reserved) != 3 || exceeded != callers-3 {
		t.Fatalf("reserved=%d exceeded=%d want 3/%d", len(reserved), exceeded, callers-3)
	}
	used, err := UsageForMonth(ctx, pool, clientID, now)
	if err != nil || used != 900 {
		t.Fatalf("used=%d err=%v want 900", used, err)
	}

	// Simulate eviction/restart between admission and the next request. The
	// rebuild must include every active reservation, not just one usage row.
	if err := rdb.Del(ctx, MonthKeyAt(clientID, now)).Err(); err != nil {
		t.Fatal(err)
	}
	remaining, _, err := CheckAt(ctx, pool, rdb, clientID, 1000, now)
	if err != nil || remaining != 100 {
		t.Fatalf("remaining=%d err=%v want 100", remaining, err)
	}
	if _, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 101, now); !IsExceeded(err) {
		t.Fatalf("over-budget reserve err=%v want QuotaExceeded", err)
	}

	if err := reserved[0].Release(ctx, pool, rdb); err != nil {
		t.Fatal(err)
	}
	if err := reserved[0].Release(ctx, pool, rdb); err != nil {
		t.Fatalf("idempotent release: %v", err)
	}
	if err := CommitReservation(ctx, pool, rdb, reserved[0], "model", "chat", 10, 10, 0.01); !errors.Is(err, ErrReservationReleased) {
		t.Fatalf("commit after release err=%v want ErrReservationReleased", err)
	}
	used, err = UsageForMonth(ctx, pool, clientID, now)
	if err != nil || used != 600 {
		t.Fatalf("used after one release=%d err=%v want 600", used, err)
	}
}

func TestReserveIncludesCommittedUsageAndActiveEstimates(t *testing.T) {
	ctx, pool, rdb, clientID := setup(t)
	now := time.Now().UTC()
	if _, err := pool.Exec(ctx, `INSERT INTO public.usage (client_id, tokens_in, tokens_out, model, kind) VALUES ($1, 500, 100, 'm', 'chat')`, clientID); err != nil {
		t.Fatal(err)
	}
	if _, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 401, now); !IsExceeded(err) {
		t.Fatalf("reserve against committed usage err=%v want QuotaExceeded", err)
	}
	res, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 400, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 1, now); !IsExceeded(err) {
		t.Fatalf("reserve against committed + active err=%v want QuotaExceeded", err)
	}
	used, err := UsageForMonth(ctx, pool, clientID, now)
	if err != nil || used != 1000 {
		t.Fatalf("used=%d err=%v want 600 committed + 400 active", used, err)
	}
	if err := res.Release(ctx, pool, rdb); err != nil {
		t.Fatal(err)
	}
	used, err = UsageForMonth(ctx, pool, clientID, now)
	if err != nil || used != 600 {
		t.Fatalf("used after release=%d err=%v want 600", used, err)
	}
}

func TestReserveCommitIsAtomicAndIdempotent(t *testing.T) {
	ctx, pool, rdb, clientID := setup(t)
	now := time.Now().UTC()
	res, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 400, now)
	if err != nil {
		t.Fatal(err)
	}
	var status string
	var estimate int64
	if err := pool.QueryRow(ctx, `SELECT status, estimated_tokens FROM public.quota_reservations WHERE request_id=$1 AND billing_month=$2`,
		res.RequestID, res.BillingMonth).Scan(&status, &estimate); err != nil {
		t.Fatal(err)
	}
	if status != "active" || estimate != 400 {
		t.Fatalf("persisted status=%s estimate=%d", status, estimate)
	}

	if err := CommitReservation(ctx, pool, rdb, res, "model", "chat", 40, 60, 0.01); err != nil {
		t.Fatal(err)
	}
	var rows, actual int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.usage WHERE client_id=$1`, clientID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT actual_tokens FROM public.quota_reservations WHERE request_id=$1 AND billing_month=$2`,
		res.RequestID, res.BillingMonth).Scan(&actual); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || actual != 100 {
		t.Fatalf("usage rows=%d actual=%d want 1/100", rows, actual)
	}
	used, err := UsageForMonth(ctx, pool, clientID, now)
	if err != nil || used != 100 {
		t.Fatalf("used=%d err=%v want actual 100, not estimate 400", used, err)
	}

	if err := CommitReservation(ctx, pool, rdb, res, "model", "chat", 40, 60, 0.01); err != nil {
		t.Fatalf("identical retry: %v", err)
	}
	if err := CommitReservation(ctx, pool, rdb, res, "model", "chat", 41, 60, 0.01); !errors.Is(err, ErrReservationConflict) {
		t.Fatalf("conflicting retry err=%v", err)
	}
	if err := res.Release(ctx, pool, rdb); !errors.Is(err, ErrReservationCommitted) {
		t.Fatalf("release after commit err=%v", err)
	}
	if _, err := ReserveAt(ctx, pool, rdb, res.RequestID, clientID, 1000, 400, now); !errors.Is(err, ErrReservationCommitted) {
		t.Fatalf("re-dispatch finalized request err=%v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.usage WHERE client_id=$1`, clientID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("idempotent retry inserted %d rows", rows)
	}
}

func TestCommitFailureRollsBackUsageAndRetainsReservation(t *testing.T) {
	ctx, pool, rdb, clientID := setup(t)
	now := time.Now().UTC()
	res, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 400, now)
	if err != nil {
		t.Fatal(err)
	}
	// The usage kind CHECK rejects the INSERT. The reservation update must roll
	// back with it rather than leaving a committed reservation without usage.
	if err := CommitReservation(ctx, pool, rdb, res, "model", "invalid", 40, 60, 0.01); err == nil {
		t.Fatal("invalid usage kind unexpectedly committed")
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.quota_reservations WHERE request_id=$1`, res.RequestID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.usage WHERE client_id=$1`, clientID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	used, err := UsageForMonth(ctx, pool, clientID, now)
	if err != nil {
		t.Fatal(err)
	}
	if status != "active" || rows != 0 || used != 400 {
		t.Fatalf("status=%s rows=%d used=%d want active/0/400", status, rows, used)
	}
	if err := CommitReservation(ctx, pool, rdb, res, "model", "chat", 40, 60, 0.01); err != nil {
		t.Fatalf("valid retry: %v", err)
	}
}

func TestReservationMonthBindingAcrossRollover(t *testing.T) {
	ctx, pool, rdb, clientID := setup(t)
	jan := time.Date(2026, 1, 31, 23, 59, 0, 0, time.UTC)
	feb := time.Date(2026, 2, 1, 0, 1, 0, 0, time.UTC)
	old, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 400, jan)
	if err != nil {
		t.Fatal(err)
	}
	oldReleased, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 200, jan)
	if err != nil {
		t.Fatal(err)
	}
	current, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 300, feb)
	if err != nil {
		t.Fatal(err)
	}

	// Finalization happens "late" but is attributed to January. Releasing an
	// old January request must not refund the new February counter.
	if err := CommitReservation(ctx, pool, rdb, old, "model", "chat", 50, 0, 0.01); err != nil {
		t.Fatal(err)
	}
	if err := oldReleased.Release(ctx, pool, rdb); err != nil {
		t.Fatal(err)
	}
	janUsed, err := UsageForMonth(ctx, pool, clientID, jan)
	if err != nil {
		t.Fatal(err)
	}
	febUsed, err := UsageForMonth(ctx, pool, clientID, feb)
	if err != nil {
		t.Fatal(err)
	}
	if janUsed != 50 || febUsed != 300 {
		t.Fatalf("jan=%d feb=%d want 50/300", janUsed, febUsed)
	}
	var created time.Time
	if err := pool.QueryRow(ctx, `SELECT created_at FROM public.usage WHERE client_id=$1`, clientID).Scan(&created); err != nil {
		t.Fatal(err)
	}
	if !created.Equal(MonthStart(jan)) {
		t.Fatalf("late finalization dated %s, want January", created)
	}
	janRemaining, janReset, err := CheckAt(ctx, pool, rdb, clientID, 1000, jan)
	if err != nil || janRemaining != 950 || janReset != time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("jan check remaining=%d reset=%s err=%v", janRemaining, janReset, err)
	}
	febRemaining, _, err := CheckAt(ctx, pool, rdb, clientID, 1000, feb)
	if err != nil || febRemaining != 700 {
		t.Fatalf("feb remaining=%d err=%v want 700", febRemaining, err)
	}
	if err := current.Release(ctx, pool, rdb); err != nil {
		t.Fatal(err)
	}
	febRemaining, _, err = CheckAt(ctx, pool, rdb, clientID, 1000, feb)
	if err != nil || febRemaining != 1000 {
		t.Fatalf("feb remaining after release=%d err=%v want 1000", febRemaining, err)
	}
	janUsed, err = UsageForMonth(ctx, pool, clientID, jan)
	if err != nil || janUsed != 50 {
		t.Fatalf("jan changed after February release: used=%d err=%v", janUsed, err)
	}
}

func TestFinalizationRejectsForgedClientAndMonth(t *testing.T) {
	ctx, pool, rdb, clientID := setup(t)
	now := time.Now().UTC()
	res, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 400, now)
	if err != nil {
		t.Fatal(err)
	}
	forgedClient := res
	forgedClient.ClientID = uuid.NewString()
	if err := CommitReservation(ctx, pool, rdb, forgedClient, "model", "chat", 10, 10, 0.01); !errors.Is(err, ErrReservationScopeMismatch) {
		t.Fatalf("forged client err=%v", err)
	}
	forgedMonth := res
	forgedMonth.BillingMonth = nextMonthStart(now)
	if err := CommitReservation(ctx, pool, rdb, forgedMonth, "model", "chat", 10, 10, 0.01); !errors.Is(err, ErrReservationNotFound) {
		t.Fatalf("forged month err=%v", err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.quota_reservations WHERE request_id=$1`, res.RequestID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.usage WHERE client_id=$1`, clientID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if status != "active" || rows != 0 {
		t.Fatalf("forged finalization mutated ledger: status=%s rows=%d", status, rows)
	}
}

func TestRedisOutageDoesNotAffectLedgerOrOtherReservations(t *testing.T) {
	ctx, pool, _, clientID := setup(t)
	dead := redis.NewClient(&redis.Options{
		Addr: "127.0.0.1:1", DialTimeout: 20 * time.Millisecond,
		ReadTimeout: 20 * time.Millisecond, WriteTimeout: 20 * time.Millisecond,
		MaxRetries: -1,
	})
	defer dead.Close()
	now := time.Now().UTC()
	first, err := ReserveAt(ctx, pool, dead, uuid.New(), clientID, 1000, 400, now)
	if err != nil {
		t.Fatalf("reserve during Redis outage: %v", err)
	}
	second, err := ReserveAt(ctx, pool, dead, uuid.New(), clientID, 1000, 300, now)
	if err != nil {
		t.Fatalf("second reserve during Redis outage: %v", err)
	}
	if err := CommitReservation(ctx, pool, dead, first, "model", "chat", 30, 20, 0.01); err != nil {
		t.Fatalf("commit during Redis outage: %v", err)
	}
	used, err := UsageForMonth(ctx, pool, clientID, now)
	if err != nil || used != 350 {
		t.Fatalf("used=%d err=%v want 50 actual + 300 other reservation", used, err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.quota_reservations WHERE request_id=$1`, second.RequestID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "active" {
		t.Fatalf("other reservation status=%s want active", status)
	}
	remaining, _, err := CheckAt(ctx, pool, dead, clientID, 1000, now)
	if err != nil || remaining != 650 {
		t.Fatalf("check during Redis outage remaining=%d err=%v", remaining, err)
	}
	if err := second.Release(ctx, pool, dead); err != nil {
		t.Fatalf("release during Redis outage: %v", err)
	}
	used, err = UsageForMonth(ctx, pool, clientID, now)
	if err != nil || used != 50 {
		t.Fatalf("used after release=%d err=%v want 50", used, err)
	}
}

func TestUnknownUsageRetainsActiveReservation(t *testing.T) {
	ctx, pool, rdb, clientID := setup(t)
	now := time.Now().UTC()
	res, err := ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 400, now)
	if err != nil {
		t.Fatal(err)
	}
	// An interrupted/unknown provider call intentionally has no finalization.
	used, err := UsageForMonth(ctx, pool, clientID, now)
	if err != nil || used != int64(res.Estimate) {
		t.Fatalf("used=%d err=%v want retained estimate %d", used, err, res.Estimate)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.quota_reservations WHERE request_id=$1`, res.RequestID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "active" {
		t.Fatalf("status=%s want active", status)
	}
}
