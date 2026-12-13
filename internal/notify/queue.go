// Package notify is the notification queue for the sports vertical.
//
// The design goal: a booking must NEVER depend on notifications being up.
// When a booking is confirmed, the handler enqueues a notification job
// and returns 201 immediately. A drain loop sends via the configured
// Sender, retrying with backoff.
//
// No automated WhatsApp sender ships: the previous WaMeSender only
// logged a deep link and returned success — a lie dressed as delivery.
// Automated delivery is email-shaped (to + subject + body) and belongs
// in a real Sender implementation; until one is wired, the queue is
// enqueued-but-not-drained and jobs stay visible rather than consumed.
//
// DURABLE, NOT IN-PROCESS. This used to be a channel drained by a
// worker goroutine. That is correct on a long-running host but silently
// loses every job on a serverless runtime: the handler returns 201, the
// invocation is destroyed, and the worker dies before the send. The job
// is now committed to notify_jobs at enqueue time instead.
//
// The queue is a plain table with a read counter and a visibility
// timeout - the same model pgmq uses, reimplemented so it works on any
// Postgres rather than needing the Supabase-only pgmq extension
// (migration 029). private.claim_notifications() is the SQL twin of
// Drain() for the Supabase driver.
//
// DRIVERS. Start() drains on a ticker and is correct for long-running
// hosts (Laragon, VPS, Railway). On serverless (Vercel,
// BACKGROUND_TICKERS=false) NOTHING drains this queue: the
// deliver-notification Edge Function exists in-tree but is never
// deployed (ops/RUNBOOK-delivery.md), so pending rows accumulate
// until a real Sender is wired — retention only deletes archived
// rows. The historical webhook+pg_cron drain design was never
// installed. Mutual exclusion comes from the visibility timeout, so
// a driver that dies before delete makes the row reappear rather
// than losing it.
//
// DONE: Phase 4 (sports vertical, WhatsApp queue) / STANDARDS A, E
package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/safe"
	"github.com/davinakmalyasha/agents-proxy/internal/tenanthealth"
)

// Sender delivers a message to a phone number.
type Sender interface {
	// Send delivers text to the given phone (E.164 or local format).
	// Return an error to trigger a retry.
	Send(ctx context.Context, to, text string) error
}

// Job is one queued notification.
type Job struct {
	To   string `json:"to"`
	Text string `json:"text"`
}

const (
	// maxAttempts caps claims before the job is archived. Past this the
	// job stops being retried but is kept in pgmq's archive table for
	// inspection; the old in-process queue logged and discarded.
	//
	// Counted from pgmq's own read_ct (which increments on every read),
	// not from a field in the payload. read_ct survives a driver restart
	// for free, and a successful claim deletes the message so it never
	// inflates the count.
	maxAttempts = 3
	// drainEvery is the drain cadence when Start() drives it.
	drainEvery = 5 * time.Second
	// vtInterval is the visibility timeout: how long a claimed job stays
	// hidden from other drivers before it reappears.
	vtInterval = "60 seconds"
	// drainBatch bounds one pass.
	drainBatch = 20
)

// ErrNoAutomatedSender is returned by Drain when no real Sender is
// wired. The previous WaMeSender logged a link and returned nil, which
// deleted rows as if delivered. Failing closed keeps jobs visible for
// inspection instead.
var ErrNoAutomatedSender = fmt.Errorf("notify: no automated sender wired (email/provider sender required)")

// NoopSender fails closed: it exists only so Start() can be called
// without a real delivery channel, and its error keeps the queue's
// retry/archive semantics honest.
type NoopSender struct{}

func (NoopSender) Send(_ context.Context, _, _ string) error { return ErrNoAutomatedSender }

// MaskRecipient keeps only the last four characters of a phone number for
// logs. The full recipient and message body are PII.
func MaskRecipient(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 4 {
		return "***"
	}
	return "***" + s[len(s)-4:]
}

// Queue is the durable notification queue backed by notify_jobs.
type Queue struct {
	pool   *pgxpool.Pool
	stopCh chan struct{}
	wg     sync.WaitGroup
	once   sync.Once
}

// New creates a queue over the given pool. Start must be called to
// begin draining on long-running hosts; on serverless Start is never
// called and no sender is wired (see file header).
func New(pool *pgxpool.Pool) *Queue {
	return &Queue{pool: pool, stopCh: make(chan struct{})}
}

// Enqueue durably records a job. Non-blocking by construction: one
// INSERT. Returns an error only on a database failure, which callers
// should log and ignore - a booking must never fail because the
// notification queue was briefly unavailable.
//
// The write goes through private.enqueue_notification (migration 101),
// owned by delivery_worker. notify_jobs is FORCE RLS, so the runtime
// has no table grant and does not need the admin credential.
//
// Accepted edge case: the booking handler calls this before its
// transaction commits (bookings/feature.go:245 vs the WriteJSON on
// :249), so a crash in that window can leave a notification for a
// booking that never committed. Making it atomic would mean threading a
// pgx.Tx through NotifyFunc at every call site; not worth the blast
// radius for a crash-only window.
func (q *Queue) Enqueue(ctx context.Context, tenantID, to, text string) error {
	var id int64
	if err := q.pool.QueryRow(ctx,
		`SELECT private.enqueue_notification($1, $2, $3)`,
		tenantID, to, text).Scan(&id); err != nil {
		return fmt.Errorf("insert notify job: %w", err)
	}
	return nil
}

// Drain processes up to drainBatch jobs. Sends with the given Sender,
// deleting on success and leaving failed jobs for the visibility
// timeout to reappear. Returns (sent, failed).
//
// At-least-once: a send that succeeds but is followed by a crash
// before delete will be delivered again; a real provider should dedupe
// on its own message id.
func (q *Queue) Drain(ctx context.Context, s Sender) (sent, failed int) {
	rows, err := q.pool.Query(ctx,
		`SELECT private.claim_notifications_v2($1, $2::interval)::text`,
		drainBatch, vtInterval)
	if err != nil {
		slog.Warn("notify drain read", "err", err)
		return 0, 0
	}
	type claimed struct {
		id     int64
		tenant string
		readCt int32
		job    Job
	}
	var batch []claimed
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			slog.Warn("notify drain scan", "err", err)
			rows.Close()
			return sent, failed
		}
		var payload struct {
			ID       int64  `json:"id"`
			TenantID string `json:"tenant_id"`
			To       string `json:"to"`
			Text     string `json:"text"`
			ReadCt   int32  `json:"read_ct"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			slog.Warn("notify drain payload", "err", err)
			continue
		}
		batch = append(batch, claimed{
			id: payload.ID, tenant: payload.TenantID, readCt: payload.ReadCt,
			job: Job{To: payload.To, Text: payload.Text},
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.Warn("notify drain rows", "err", err)
		return sent, failed
	}

	for _, c := range batch {
		// Quarantine fence: a fenced tenant's jobs wait. Undo the claim's
		// read_ct bump and park visibility 5 minutes out, so the hold
		// burns neither attempts nor CPU. Never delete, never archive.
		if fenced, reason := tenanthealth.Check(c.tenant); fenced {
			slog.Warn("quarantined tenant notify held", "tenant", c.tenant, "reason", reason, "id", c.id)
			q.holdClaim(ctx, c.id)
			continue
		}
		sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.Send(sendCtx, c.job.To, c.job.Text)
		cancel()
		// read_ct was already incremented by the claim, and UPDATE
		// ... RETURNING yields the NEW value, so this IS the attempt
		// number. Adding another 1 here double-counts and burns the
		// retry budget one send early.
		attempts := int(c.readCt)
		switch {
		case err == nil:
			q.delete(ctx, c.id)
			sent++
		case attempts >= maxAttempts:
			slog.Error("notify archived after retries", "to", MaskRecipient(c.job.To),
				"id", c.id, "attempts", attempts, "err", err)
			q.archive(ctx, c.id)
			failed++
		default:
			// Leave it: the visibility timeout brings it back on the
			// next pass with read_ct one higher.
			slog.Warn("notify send failed, will retry", "to", MaskRecipient(c.job.To),
				"id", c.id, "attempts", attempts, "err", err)
			failed++
		}
	}
	return sent, failed
}

func (q *Queue) delete(ctx context.Context, id int64) {
	var ok bool
	if err := q.pool.QueryRow(ctx,
		`SELECT private.delete_notification($1)`, id).Scan(&ok); err != nil {
		// Sent but not deleted: at-least-once becomes duplicate send.
		slog.Error("notify delete failed, may resend", "id", id, "err", err)
	}
}

// holdClaim parks a quarantined tenant's job: undo the claim's read_ct
// bump and push visibility out, so the hold burns neither attempts nor
// CPU. The job resumes on its own once the tenant is released.
func (q *Queue) holdClaim(ctx context.Context, id int64) {
	var ok bool
	if err := q.pool.QueryRow(ctx,
		`SELECT private.hold_notification($1, interval '5 minutes')`, id).Scan(&ok); err != nil {
		slog.Warn("notify hold failed", "id", id, "err", err)
	}
}

func (q *Queue) archive(ctx context.Context, id int64) {
	var ok bool
	if err := q.pool.QueryRow(ctx,
		`SELECT private.archive_notification($1)`, id).Scan(&ok); err != nil {
		// Doomed job never archived: retried forever, burning budget.
		slog.Error("notify archive failed, job retries forever", "id", id, "err", err)
	}
}

// Start launches the drain loop. Long-running hosts only — on
// serverless nothing drains notify_jobs (no sender is deployed).
func (q *Queue) Start(s Sender) {
	q.once.Do(func() {
		q.wg.Add(1)
		go q.worker(s)
	})
}

// Stop signals the drain loop to exit and waits briefly for it.
func (q *Queue) Stop() {
	select {
	case <-q.stopCh:
	default:
		close(q.stopCh)
	}
	done := make(chan struct{})
	go func() { q.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		slog.Warn("notify drain did not stop in time")
	}
}

func (q *Queue) worker(s Sender) {
	defer q.wg.Done()
	t := time.NewTicker(drainEvery)
	defer t.Stop()
	for {
		select {
		case <-q.stopCh:
			return
		case <-t.C:
			safe.Run("notify.drain", func() { q.Drain(context.Background(), s) })
		}
	}
}

// MakeWaMeLink is a tiny helper so callers can build the link
// without a Sender (e.g. to echo it in an API response).
func MakeWaMeLink(to, text string) string {
	return "https://wa.me/" + url.PathEscape(to) + "?text=" + url.QueryEscape(text)
}
