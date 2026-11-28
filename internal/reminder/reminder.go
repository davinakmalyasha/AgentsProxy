// Package reminder is the due-reminder scheduler for the agentic
// layer. A goroutine polls agent_reminders for due rows and sends
// them through the configured delivery transport, then marks them sent.
//
// Telegram delivery was deleted. Until the PWA delivery transport lands,
// a scheduler without a sender preserves pending rows instead of
// claiming or dead-lettering them.
//
// The sender is a func so tests can inject a fake and the future PWA
// transport can plug in here.
//
// TWO DRIVERS, ONE CLAIM. This ticker is the driver for long-running
// hosts (Laragon, VPS, Railway). On serverless (Vercel) it is disabled
// via BACKGROUND_TICKERS=false and a Supabase Edge Function driven by
// pg_cron delivers instead. Every path claims a row by atomically
// flipping status to 'sending' and stamping claimed_at; drivers only
// read status='pending', so the other driver can never see a claimed
// row. private.reap_stale_claims() hands back rows orphaned by a crash.
// The claim/complete RPCs are owned by delivery_worker and granted to
// app_runtime, so this scheduler no longer needs the admin pool.
// See migrations 030_reminder_claim.sql, 031_delivery_roles.sql and
// 101_least_privilege_roles.sql.
//
// DONE: Phase 5 (reminders) / STANDARDS A, E
package reminder

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/safe"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/tenanthealth"
)

// maxConcurrentSends bounds how many reminders a single tick delivers
// in parallel. A modest fan-out keeps one slow destination from stalling
// every other tenant's reminders while still bounding outbound load.
const maxConcurrentSends = 8

// SendFunc delivers a reminder to a recipient. The recipient is the
// push recipient_ref (migration 057), resolved to subscriptions at
// send time — never a bare address. Tenant scopes the lookup.
type SendFunc func(ctx context.Context, tenantID, recipientRef, text string) error

// Scheduler polls for due reminders.
type Scheduler struct {
	Pool   *pgxpool.Pool
	Send   SendFunc // nil until the PWA delivery transport lands
	Every  time.Duration
	stopCh chan struct{}
}

// New returns a scheduler (not yet running).
func New(pool *pgxpool.Pool, send SendFunc) *Scheduler {
	return &Scheduler{Pool: pool, Send: send, Every: time.Minute, stopCh: make(chan struct{})}
}

// Start launches the polling goroutine.
func (s *Scheduler) Start() {
	go s.loop()
}

// Stop signals the goroutine to exit.
func (s *Scheduler) Stop() {
	close(s.stopCh)
}

func (s *Scheduler) loop() {
	ticker := time.NewTicker(s.Every)
	defer ticker.Stop()
	safe.Run("reminder.tick", s.Tick) // fire once immediately
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			safe.Run("reminder.tick", s.Tick)
		}
	}
}

type dueReminder struct {
	id           string
	tenant       string
	recipient    string
	recipientRef string
	text         string
	attempts     int
	claimedAt    time.Time
}

// Tick processes one batch of due reminders.
func (s *Scheduler) Tick() {
	if s.Send == nil {
		// No delivery transport is configured. Do not claim rows: claiming
		// would move them to 'sending' and the missing sender would then
		// dead-letter reminders that a future PWA transport could deliver.
		slog.Warn("reminder delivery unavailable; preserving pending rows until PWA transport lands")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// CLAIM due, pending reminders through the delivery_worker definer
	// (migration 059). The function flips status to 'sending', stamps
	// claimed_at and skips quarantined tenants in one statement, so the
	// runtime credential no longer needs BYPASSRLS or table grants.
	rows, err := s.Pool.Query(ctx,
		`SELECT private.claim_due_reminders($1)::text`, 50)
	if err != nil {
		slog.Warn("reminder query", "err", err)
		return
	}
	defer rows.Close()
	var batch []dueReminder
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			slog.Warn("reminder scan", "err", err)
			return
		}
		var payload struct {
			ID           string    `json:"id"`
			TenantID     string    `json:"tenant_id"`
			ChatID       string    `json:"chat_id"`
			Text         string    `json:"text"`
			Attempts     int       `json:"attempts"`
			RecipientRef string    `json:"recipient_ref"`
			ClaimedAt    time.Time `json:"claimed_at"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			slog.Warn("reminder payload", "err", err)
			continue
		}
		batch = append(batch, dueReminder{
			id: payload.ID, tenant: payload.TenantID,
			recipient: payload.ChatID, recipientRef: payload.RecipientRef,
			text: payload.Text, attempts: payload.Attempts,
			claimedAt: payload.ClaimedAt,
		})
	}
	if err := rows.Err(); err != nil {
		slog.Warn("reminder rows", "err", err)
		return
	}

	// Deliver concurrently, each row under its own deadline so a slow
	// destination can't eat the whole batch context. The batch ctx (10s) is
	// only for the SELECT/UPDATE bookkeeping.
	sem := make(chan struct{}, maxConcurrentSends)
	var wg sync.WaitGroup
	for _, d := range batch {
		d := d
		// Quarantine fence: a fenced tenant's rows wait in pending. The
		// claim already flipped them to sending, so release the claim
		// without burning attempts — never send, never dead-letter.
		if q, reason := tenanthealth.Check(d.tenant); q {
			slog.Warn("quarantined tenant reminder held", "tenant", d.tenant, "reason", reason, "id", d.id)
			s.releaseClaim(ctx, d)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				// Release the slot even if sendOne panics. Without this
				// defer, one poison row permanently consumes a slot; eight
				// of them stall reminders for every tenant.
				defer func() {
					<-sem
					if p := recover(); p != nil {
						slog.Error("reminder send panic recovered", "id", d.id, "tenant", d.tenant, "panic", p)
					}
				}()
			case <-ctx.Done():
				return
			}
			rowCtx, rowCancel := context.WithTimeout(ctx, 8*time.Second)
			defer rowCancel()
			s.sendOne(rowCtx, d)
		}()
	}
	wg.Wait()
}

func (s *Scheduler) sendOne(ctx context.Context, d dueReminder) {
	// No per-tick recipient validation: routability is enforced at
	// creation (set_reminder requires recipient_ref) and an empty ref
	// fails transiently in deliver, preserving the row. The old
	// int64-parse dead-letter path died with the Telegram transport —
	// poison rows of that shape cannot be created anymore.
	sendErr := s.deliver(ctx, d)
	if sendErr != nil {
		if errors.Is(sendErr, errHandledDead) {
			return // already dead-lettered inside deliver
		}
		if errors.Is(sendErr, errNoSubscriptions) {
			// No addressability yet (no devices subscribed, or an
			// empty recipient_ref on a pre-push row): hold the row in
			// pending WITHOUT burning attempts. Missing address is
			// not a delivery failure — bumping here would dead-letter
			// every reminder within 5 ticks of the sender going live
			// before any device subscribes.
			s.releaseClaim(ctx, d)
			return
		}
		slog.Warn("reminder send", "id", d.id, "err", sendErr)
		s.bumpAttempts(ctx, d)
		return
	}
	// Mark sent. Scoped by claimed_at inside the definer: if the reaper
	// already handed this row back to another driver, the function returns
	// false and we must NOT report success.
	var ok bool
	if err := s.Pool.QueryRow(ctx,
		`SELECT private.complete_reminder_v2($1::uuid, $2, 'sent')`,
		d.id, d.claimedAt).Scan(&ok); err != nil {
		slog.Warn("reminder mark sent failed, will retry", "id", d.id, "err", err)
		return
	}
	if !ok {
		slog.Warn("reminder claim lost before mark sent", "id", d.id)
	}
}

// deliver sends through the configured transport. Without a sender it
// returns an error without dead-lettering, so Tick's early return (and
// the claim-scoped updates) preserve rows until PWA delivery lands.
func (s *Scheduler) deliver(ctx context.Context, d dueReminder) error {
	if s.Send == nil {
		return errors.New("reminder delivery unavailable")
	}
	return s.Send(ctx, d.tenant, d.recipientRef, "⏰ Reminder: "+d.text)
}

var errHandledDead = errors.New("reminder dead-lettered")

// maxAttempts caps send retries; beyond it the row is dead-lettered.
const maxAttempts = 5

// bumpAttempts records a transient send failure and releases the claim
// so the row becomes visible to the next tick. Mirrors the retired
// private.fail_reminder (dropped in 055) including maxAttempts = 5.
//
// The claim design forces one change from the original: the old query
// left `status` untouched because rows were never claimed. A claimed
// row must be reset to 'pending' explicitly or it stays invisible to
// every driver forever.
func (s *Scheduler) bumpAttempts(ctx context.Context, d dueReminder) {
	var ok bool
	if err := s.Pool.QueryRow(ctx,
		`SELECT private.bump_reminder($1::uuid, $2, $3)`,
		d.id, d.claimedAt, maxAttempts).Scan(&ok); err != nil {
		slog.Warn("reminder bump failed, will retry", "id", d.id, "err", err)
		return
	}
	if !ok {
		slog.Warn("reminder claim lost before bump", "id", d.id)
	}
}

// releaseClaim hands a claimed row back to pending without touching
// attempts. Used for quarantine holds: the row must wait, not retry.
func (s *Scheduler) releaseClaim(ctx context.Context, d dueReminder) {
	var ok bool
	if err := s.Pool.QueryRow(ctx,
		`SELECT private.release_reminder($1::uuid, $2)`,
		d.id, d.claimedAt).Scan(&ok); err != nil {
		slog.Warn("reminder release failed, reaper will recover", "id", d.id, "err", err)
	}
}

func (s *Scheduler) markDead(ctx context.Context, d dueReminder, reason string) {
	// Dead-lettering is permanent data loss signal: it pages.
	slog.Error("reminder dead-lettered", "id", d.id, "reason", reason)
	var ok bool
	if err := s.Pool.QueryRow(ctx,
		`SELECT private.complete_reminder_v2($1::uuid, $2, 'dead')`,
		d.id, d.claimedAt).Scan(&ok); err != nil {
		slog.Error("reminder dead-letter write failed", "id", d.id, "err", err)
		return
	}
	if !ok {
		slog.Warn("reminder claim lost before dead-letter", "id", d.id)
	}
}
