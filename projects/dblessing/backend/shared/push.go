package shared

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/davinakmalyasha/agents-proxy/internal/projecthooks"
)

// PushJob is one best-effort Web Push delivery for an inbox row that
// was just committed. UserID is a dblessing_users id; DispatchPush
// resolves it to the platform push identity (email) — subscriptions
// key on user_ref=email (POST /v1/push/subscriptions), inbox rows
// key on uuid.
type PushJob struct {
	UserID string
	Title  string
	Body   string
	URL    string
	Tag    string
}

// DispatchPush resolves recipients to emails in ONE tenant read and
// sends each job through projecthooks.PushSender. It is strictly
// post-commit and best-effort: a nil hook (VAPID unset), a failed
// resolution, or a failed send logs and returns — the inbox row is
// the source of truth and already committed. Callers must call it
// AFTER their transaction succeeds, never inside it.
func DispatchPush(ctx context.Context, pool *pgxpool.Pool, tenantID string, jobs []PushJob) {
	hook := projecthooks.PushSender
	if hook == nil || len(jobs) == 0 {
		return
	}
	// Detached + bounded (mirrors the BookingNotify install): a
	// client disconnect after commit must not drop the push, and a
	// stalled push service must not hold the caller open. The inbox
	// row is already committed — this is purely best-effort.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	// De-duplicate recipient ids for the resolution query.
	seen := map[string]bool{}
	var ids []string
	for _, j := range jobs {
		if j.UserID != "" && !seen[j.UserID] {
			seen[j.UserID] = true
			ids = append(ids, j.UserID)
		}
	}
	if len(ids) == 0 {
		return
	}
	emails := map[string]string{}
	err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, email FROM dblessing_users
			 WHERE tenant_id = $1 AND is_active AND id = ANY($2::uuid[])`,
			tenantID, ids)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, email string
			if err := rows.Scan(&id, &email); err != nil {
				return err
			}
			emails[id] = email
		}
		return rows.Err()
	})
	if err != nil {
		slog.Warn("push dispatch: email resolution failed", "tenant", tenantID, "err", err)
		return
	}
	// Bounded-parallel sends (8 workers): a mass reminder morning
	// fans out to hundreds of devices; sequential 8s/endpoint
	// timeouts would silently drop the tail inside the 15s budget.
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, j := range jobs {
		email := emails[j.UserID]
		if email == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(j PushJob, email string) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := hook(ctx, tenantID, email, projecthooks.PushPayload{
				Title: j.Title, Body: j.Body, URL: j.URL, Tag: j.Tag,
			}); err != nil {
				slog.Warn("push dispatch: send failed", "tenant", tenantID, "tag", j.Tag, "err", err)
			}
		}(j, email)
	}
	wg.Wait()
}
