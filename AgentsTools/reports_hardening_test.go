package agentstools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/redisx"
)

type fakeReportTicketStore struct {
	initial      takenReportTicket
	available    bool
	takes        int
	restores     int
	restoredTTL  time.Duration
	restoredRaw  []byte
	restoreError error
}

func (s *fakeReportTicketStore) Take(context.Context, string) (takenReportTicket, error) {
	s.takes++
	if !s.available {
		return takenReportTicket{}, ErrReportTicketUnavailable
	}
	s.available = false
	return s.initial, nil
}

func (s *fakeReportTicketStore) Peek(context.Context, string) (string, error) {
	if !s.available {
		return "", ErrReportTicketUnavailable
	}
	return s.initial.raw, nil
}

func (s *fakeReportTicketStore) Restore(_ context.Context, _ string, raw []byte, ttl time.Duration) (bool, error) {
	s.restores++
	s.restoredTTL = ttl
	s.restoredRaw = append([]byte(nil), raw...)
	if s.restoreError != nil {
		return false, s.restoreError
	}
	s.initial = takenReportTicket{raw: string(raw), ttl: ttl}
	s.available = true
	return true, nil
}

type flakyReportStorage struct {
	loads  atomic.Int32
	fail   bool
	data   []byte
	delete map[string]error
}

func (s *flakyReportStorage) Save(context.Context, string, string, []byte) (string, error) {
	return "", nil
}

func (s *flakyReportStorage) Load(context.Context, string, string) (string, []byte, error) {
	if s.fail || s.loads.Add(1) == 1 {
		return "", nil, errors.New("temporary storage outage")
	}
	return "report.xlsx", s.data, nil
}

func (s *flakyReportStorage) Delete(_ context.Context, _ string, key string) error {
	return s.delete[key]
}

func ticketFixture(t *testing.T, token string, failedLoads int, ttl time.Duration) takenReportTicket {
	t.Helper()
	raw, err := json.Marshal(reportTicket{
		Tenant:      "acme",
		File:        "report.xlsx",
		JTI:         reportTokenHash(token),
		FailedLoads: failedLoads,
	})
	if err != nil {
		t.Fatal(err)
	}
	return takenReportTicket{raw: string(raw), ttl: ttl}
}

func TestResolveTicketRestoresAfterTransientLoadFailure(t *testing.T) {
	oldStorage := ReportStorage
	ReportStorage = &flakyReportStorage{data: []byte("xlsx")}
	t.Cleanup(func() { ReportStorage = oldStorage })

	token := strings.Repeat("a", 64)
	store := &fakeReportTicketStore{
		initial:   ticketFixture(t, token, 0, 9*time.Minute),
		available: true,
	}
	tenant, filename, data, err := resolveTicketWithStore(context.Background(), token+".xlsx", store)
	if err == nil || !ReportLoadRetryable(err) {
		t.Fatalf("first load err=%v, want retryable", err)
	}
	if store.restores != 1 || store.restoredTTL != reportRetryTTL {
		t.Fatalf("restore count/ttl=%d/%v, want 1/%v", store.restores, store.restoredTTL, reportRetryTTL)
	}
	var restored reportTicket
	if err := json.Unmarshal(store.restoredRaw, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.FailedLoads != 1 {
		t.Fatalf("restored failedLoads=%d, want 1", restored.FailedLoads)
	}

	tenant, filename, data, err = resolveTicketWithStore(context.Background(), token, store)
	if err != nil || tenant != "acme" || filename != "report.xlsx" || string(data) != "xlsx" {
		t.Fatalf("retry tenant=%q filename=%q data=%q err=%v", tenant, filename, data, err)
	}
	if store.takes != 2 {
		t.Fatalf("takes=%d, want 2", store.takes)
	}
	if _, _, _, err := resolveTicketWithStore(context.Background(), token, store); !errors.Is(err, ErrReportTicketUnavailable) {
		t.Fatalf("third use err=%v, want unavailable", err)
	}
}

func TestResolveTicketRetryIsBoundedAndNeverExtendsTTL(t *testing.T) {
	oldStorage := ReportStorage
	ReportStorage = &flakyReportStorage{fail: true}
	t.Cleanup(func() { ReportStorage = oldStorage })

	token := strings.Repeat("b", 64)
	remaining := 45 * time.Second
	store := &fakeReportTicketStore{
		initial:   ticketFixture(t, token, 0, remaining),
		available: true,
	}
	for i := 0; i < reportLoadMaxRetries; i++ {
		_, _, _, err := resolveTicketWithStore(context.Background(), token, store)
		if err == nil || !ReportLoadRetryable(err) {
			t.Fatalf("attempt %d err=%v, want retryable", i+1, err)
		}
		if store.restoredTTL != remaining {
			t.Fatalf("attempt %d restored ttl=%v, want %v", i+1, store.restoredTTL, remaining)
		}
	}
	_, _, _, err := resolveTicketWithStore(context.Background(), token, store)
	if err == nil || ReportLoadRetryable(err) {
		t.Fatalf("final attempt err=%v, want non-retryable", err)
	}
	if store.restores != reportLoadMaxRetries || store.available {
		t.Fatalf("restores=%d available=%v, want bounded exhausted ticket", store.restores, store.available)
	}
}

func TestResolveTicketFailedRestoreIsNotRetryable(t *testing.T) {
	oldStorage := ReportStorage
	ReportStorage = &flakyReportStorage{fail: true}
	t.Cleanup(func() { ReportStorage = oldStorage })

	token := strings.Repeat("c", 64)
	store := &fakeReportTicketStore{
		initial:      ticketFixture(t, token, 0, time.Minute),
		available:    true,
		restoreError: errors.New("redis unavailable"),
	}
	_, _, _, err := resolveTicketWithStore(context.Background(), token, store)
	if err == nil || ReportLoadRetryable(err) {
		t.Fatalf("err=%v, want non-retryable after failed restore", err)
	}
}

func TestResolveTicketRedisRetryAndAtomicOneTimeUse(t *testing.T) {
	rawURL := os.Getenv("TEST_REDIS_URL")
	if rawURL == "" {
		t.Skip("TEST_REDIS_URL not set — skipping Redis ticket integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rdb, err := redisx.NewClient(ctx, rawURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	oldRDB, oldStorage := ReportRDB, ReportStorage
	ReportRDB = rdb
	t.Cleanup(func() { ReportRDB, ReportStorage = oldRDB, oldStorage })

	token := strings.Repeat("d", 64)
	key := reportTokenPrefix + token
	firstKey := key
	t.Cleanup(func() {
		_ = rdb.Del(context.Background(), firstKey).Err()
		_ = rdb.Del(context.Background(), key).Err()
	})
	fixture := ticketFixture(t, token, 0, time.Minute)
	if err := rdb.Set(ctx, key, fixture.raw, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	ReportStorage = &flakyReportStorage{data: []byte("xlsx")}
	if _, _, _, err := ResolveTicket(ctx, token); err == nil || !ReportLoadRetryable(err) {
		t.Fatalf("first Redis-backed load err=%v, want retryable", err)
	}
	if _, _, _, err := ResolveTicket(ctx, token); err != nil {
		t.Fatalf("Redis-backed retry failed: %v", err)
	}
	if _, _, _, err := ResolveTicket(ctx, token); !errors.Is(err, ErrReportTicketUnavailable) {
		t.Fatalf("reused Redis ticket err=%v, want unavailable", err)
	}

	// A fresh ticket with concurrent claimants must produce exactly one
	// successful load; the atomic Lua take prevents duplicate downloads.
	token = strings.Repeat("e", 64)
	key = reportTokenPrefix + token
	fixture = ticketFixture(t, token, 0, time.Minute)
	if err := rdb.Set(ctx, key, fixture.raw, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	storage := &flakyReportStorage{data: []byte("xlsx")}
	storage.loads.Store(1) // first call should succeed for this fixture
	ReportStorage = storage
	start := make(chan struct{})
	var wg sync.WaitGroup
	var successes atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, _, _, err := ResolveTicket(ctx, token); err == nil {
				successes.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := successes.Load(); got != 1 {
		t.Fatalf("concurrent successful downloads=%d, want 1", got)
	}
}

func TestDeleteExpiredReportBatchKeepsFailedManifests(t *testing.T) {
	oldStorage := ReportStorage
	storage := &flakyReportStorage{delete: map[string]error{"bad.xlsx": errors.New("storage delete failed")}}
	ReportStorage = storage
	t.Cleanup(func() { ReportStorage = oldStorage })

	hashes, err := deleteExpiredReportBatch(context.Background(), []expiredReport{
		{hash: "hash-a", tenant: "acme", key: "a.xlsx"},
		{hash: "hash-b", tenant: "acme", key: "bad.xlsx"},
		{hash: "hash-c", tenant: "acme", key: "c.xlsx"},
	})
	if err == nil {
		t.Fatal("expected storage delete error")
	}
	if len(hashes) != 2 || hashes[0] != "hash-a" || hashes[1] != "hash-c" {
		t.Fatalf("hashes=%v, want only successful deletes", hashes)
	}
}

// resolveTicketWithStore keeps the store-injection seam explicit in
// tests without changing the production API or making Redis a package global
// interface. It is a test helper, not a second production entry point.
func resolveTicketWithStore(ctx context.Context, token string, store reportTicketStore) (string, string, []byte, error) {
	return resolveTicket(ctx, token, store)
}
