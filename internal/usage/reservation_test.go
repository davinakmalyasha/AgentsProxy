package usage

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/davinakmalyasha/agents-proxy/internal/quota"
)

func TestRecordWithReservationRetainsUnknownThenCommitsActual(t *testing.T) {
	ctx, pool, rdb := setup(t)
	var clientID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM clients WHERE tenant_id='u'`).Scan(&clientID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	res, err := quota.ReserveAt(ctx, pool, rdb, uuid.New(), clientID, 1000, 500, now)
	if err != nil {
		t.Fatal(err)
	}

	if err := RecordWithReservation(ctx, pool, rdb, res, "m", "chat", 0, 0); !errors.Is(err, ErrUsageUnknown) {
		t.Fatalf("zero usage err=%v want ErrUsageUnknown", err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.quota_reservations WHERE request_id=$1`, res.RequestID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.usage WHERE client_id=$1`, clientID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	used, err := quota.UsageForMonth(ctx, pool, clientID, now)
	if err != nil {
		t.Fatal(err)
	}
	if status != "active" || rows != 0 || used != 500 {
		t.Fatalf("unknown usage status=%s rows=%d used=%d want active/0/500", status, rows, used)
	}

	if err := RecordWithReservation(ctx, pool, rdb, res, "m", "chat", 30, 20); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM public.quota_reservations WHERE request_id=$1`, res.RequestID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.usage WHERE client_id=$1`, clientID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	used, err = quota.UsageForMonth(ctx, pool, clientID, now)
	if err != nil {
		t.Fatal(err)
	}
	if status != "committed" || rows != 1 || used != 50 {
		t.Fatalf("finalized status=%s rows=%d used=%d want committed/1/50", status, rows, used)
	}
}

func TestRecordRebuildsCacheFromWholeMonthAfterEviction(t *testing.T) {
	ctx, pool, rdb := setup(t)
	var clientID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM clients WHERE tenant_id='u'`).Scan(&clientID); err != nil {
		t.Fatal(err)
	}
	if err := Record(ctx, pool, rdb, clientID, "m", "business", 30, 70); err != nil {
		t.Fatal(err)
	}
	key := quota.MonthKey(clientID)
	if err := rdb.Del(ctx, key).Err(); err != nil {
		t.Fatal(err)
	}
	if err := Record(ctx, pool, rdb, clientID, "m", "business", 10, 20); err != nil {
		t.Fatal(err)
	}
	got, err := rdb.Get(ctx, key).Int64()
	if err != nil {
		t.Fatal(err)
	}
	if got != 130 {
		t.Fatalf("cache=%d want 130 (both committed rows, not only the latest call)", got)
	}
}
