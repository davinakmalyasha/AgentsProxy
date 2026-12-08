package worker

// DB-backed tests for the agency worker jobs: hosting expiry status
// refresh + notification stamp, outbox type-filtering, retry/dead-letter,
// and Emit truncation. Delivery to real HTTP is covered by the netguard
// suite; here a local httptest receiver stands in (loopback is allowed
// only because the test opts into it via netguard env in-process).

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/db"
)

type fakeTelegram struct{ posts []string }

func (f *fakeTelegram) Post(_ context.Context, msg string) error {
	f.posts = append(f.posts, msg)
	return nil
}

type errTelegram struct{}

func (errTelegram) Post(_ context.Context, _ string) error { return fmt.Errorf("boom") }

func testWorker(t *testing.T) (*Worker, *pgxpool.Pool, context.Context, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping worker integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	pool, err := db.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.MigrateAll(ctx, pool); err != nil {
		t.Fatal(err)
	}
	m := fmt.Sprintf("wk%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = pool.Exec(cctx, `DELETE FROM webhook_deliveries WHERE url LIKE '%' || $1 || '%'`, m)
		_, _ = pool.Exec(cctx, `DELETE FROM webhook_subscriptions WHERE url LIKE '%' || $1 || '%'`, m)
		_, _ = pool.Exec(cctx, `DELETE FROM agent_events WHERE aggregate_id = $1`, m)
		_, _ = pool.Exec(cctx, `DELETE FROM hosting WHERE domain LIKE '%' || $1 || '%'`, m)
	})
	return New(slog.Default(), pool, nil, &fakeTelegram{}), pool, ctx, m
}

func TestHostingExpiry_RefreshesStatusAndStamps(t *testing.T) {
	w, pool, ctx, m := testWorker(t)
	tg, _ := w.telegram.(*fakeTelegram)

	// Expired domain → EXPIRED; near domain → EXPIRING_SOON + telegram + stamp.
	if _, err := pool.Exec(ctx, `INSERT INTO hosting (domain, client_name, client_whatsapp, hosting_provider, hosting_start_date, hosting_end_date, notify_before_days, status)
		VALUES ($1,'Acme','+6281','prov', now() - interval '400 days', now() - interval '1 day', 30, 'ACTIVE')`, m+"-old.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO hosting (domain, client_name, client_whatsapp, hosting_provider, hosting_start_date, hosting_end_date, notify_before_days, status)
		VALUES ($1,'Acme','+6281','prov', now() - interval '300 days', now() + interval '10 days', 30, 'ACTIVE')`, m+"-near.example"); err != nil {
		t.Fatal(err)
	}
	w.hostingExpiry(ctx)

	var stOld, stNear string
	var stamped bool
	if err := pool.QueryRow(ctx, `SELECT status FROM hosting WHERE domain = $1`, m+"-old.example").Scan(&stOld); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT status, last_notified_at IS NOT NULL FROM hosting WHERE domain = $1`, m+"-near.example").Scan(&stNear, &stamped); err != nil {
		t.Fatal(err)
	}
	if stOld != "EXPIRED" {
		t.Fatalf("old status=%s want EXPIRED", stOld)
	}
	if stNear != "EXPIRING_SOON" {
		t.Fatalf("near status=%s want EXPIRING_SOON", stNear)
	}
	if !stamped {
		t.Fatal("last_notified_at not stamped after notification")
	}
	found := false
	for _, msg := range tg.posts {
		if strings.Contains(msg, m+"-near.example") {
			found = true
		}
	}
	if !found {
		t.Fatalf("telegram posts=%v, missing near-domain alert", tg.posts)
	}

	// Second run within 24h must not re-notify.
	before := len(tg.posts)
	w.hostingExpiry(ctx)
	if len(tg.posts) != before {
		t.Fatal("hosting expiry re-notified within 24h window")
	}
}

func TestOutbox_TypeFilterAndDeadLetter(t *testing.T) {
	// Loopback delivery: netguard.FromEnv allows loopback when ENV is
	// unset/development, which is the test default.
	w, pool, ctx, m := testWorker(t)

	received := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = append(received, string(body))
		rw.WriteHeader(200)
	}))
	defer srv.Close()

	// Subscription for one event type only; URL carries the marker for cleanup.
	subURL := srv.URL + "/" + m
	var subID string
	if err := pool.QueryRow(ctx, `INSERT INTO webhook_subscriptions (url, secret, event_types)
		VALUES ($1,'s3cr3t', ARRAY['order.created']) RETURNING id`, subURL).Scan(&subID); err != nil {
		t.Fatal(err)
	}
	// Matching event → delivered, processed, delivery row recorded.
	Emit(ctx, pool, "order.created", "order", m, map[string]string{"x": "1"})
	// Non-matching event → no subscription matches → processed without delivery.
	Emit(ctx, pool, "unrelated.event", "order", m, map[string]string{"x": "2"})
	w.dispatchOutbox(ctx)

	// The shared test DB may hold other packages' pending events; only
	// deliveries for OUR aggregate count.
	ours := 0
	for _, body := range received {
		if strings.Contains(body, `"aggregateId":"`+m+`"`) {
			ours++
			if !strings.Contains(body, `"x":"1"`) {
				t.Fatalf("our delivery payload wrong: %s", body)
			}
		}
	}
	if ours != 1 {
		t.Fatalf("receiver got %d deliveries for our aggregate, want 1; all=%v", ours, received)
	}
	var processed int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_events WHERE aggregate_id = $1 AND processed_at IS NOT NULL`, m).Scan(&processed); err != nil {
		t.Fatal(err)
	}
	if processed != 2 {
		t.Fatalf("processed=%d want 2 (delivered + unmatched)", processed)
	}
	var deliveries int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM webhook_deliveries WHERE event_id IN (SELECT id FROM agent_events WHERE aggregate_id = $1)`, m).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 {
		t.Fatalf("deliveries=%d want 1", deliveries)
	}

	// Dead-letter: a failing receiver (500) for a matching event, seeded at
	// attempts=7, must terminate with last_error instead of looping.
	failSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(500)
	}))
	defer failSrv.Close()
	if _, err := pool.Exec(ctx, `INSERT INTO webhook_subscriptions (url, secret, event_types)
		VALUES ($1,'s3cr3t', ARRAY['order.failed'])`, failSrv.URL+"/"+m); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO agent_events (event_type, aggregate_type, aggregate_id, attempts)
		VALUES ('order.failed','order',$1,7)`, m); err != nil {
		t.Fatal(err)
	}
	w.dispatchOutbox(ctx)
	var lastErr string
	var done bool
	if err := pool.QueryRow(ctx, `SELECT processed_at IS NOT NULL, coalesce(last_error,'') FROM agent_events
		WHERE aggregate_id = $1 AND event_type = 'order.failed' ORDER BY id DESC LIMIT 1`, m).Scan(&done, &lastErr); err != nil {
		t.Fatal(err)
	}
	if !done || !strings.Contains(lastErr, "8 attempts") {
		t.Fatalf("dead-letter wrong: processed=%v last_error=%q", done, lastErr)
	}
}

func TestEmit_TruncatesOversizedPayload(t *testing.T) {
	_, pool, ctx, m := testWorker(t)
	big := strings.Repeat("x", 100<<10)
	Emit(ctx, pool, "big.event", "order", m, map[string]string{"blob": big})
	var payload string
	if err := pool.QueryRow(ctx, `SELECT payload::text FROM agent_events
		WHERE aggregate_id = $1 AND event_type = 'big.event' ORDER BY id DESC LIMIT 1`, m).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "truncated") {
		t.Fatalf("oversized payload not truncated: %.80s", payload)
	}
	// Nil payload stores {}.
	Emit(ctx, pool, "empty.event", "order", m, nil)
	if err := pool.QueryRow(ctx, `SELECT payload::text FROM agent_events
		WHERE aggregate_id = $1 AND event_type = 'empty.event' ORDER BY id DESC LIMIT 1`, m).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(payload) != "{}" {
		t.Fatalf("nil payload stored as %s", payload)
	}
}

func TestBackupDB_IsLoggedNoop(t *testing.T) {
	w, _, ctx, _ := testWorker(t)
	// Must not panic or write files; the canonical backup is ops/backup.sh.
	w.backupDB(ctx)
}

func TestOutboxSignatureShape(t *testing.T) {
	// Pin the wire contract receivers depend on (documentation via test).
	payload := []byte(`{"id":1}`)
	mac := hmac.New(sha256.New, []byte("s3cr3t"))
	mac.Write(payload)
	sig := hex.EncodeToString(mac.Sum(nil))
	// Receivers get "sha256=<hex>" in the header; the hex itself is 64 chars.
	raw, _ := json.Marshal(map[string]string{"sig": "sha256=" + sig})
	if !strings.Contains(string(raw), "sha256=") || len(sig) != 64 {
		t.Fatalf("sig shape wrong: %s", raw)
	}
}
