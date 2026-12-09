package worker

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// maskWA keeps only the last 4 digits of a phone number for third-party
// (Telegram) messages and logs.
func maskWA(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 4 {
		return "***"
	}
	return "***" + s[len(s)-4:]
}

type pgtypeText = pgtype.Text

// hostingExpiry mirrors the original 08:00 cron: refresh statuses, then remind
// the agency on Telegram for entries within their notify window.
func (w *Worker) hostingExpiry(ctx context.Context) {
	if _, err := w.pool.Exec(ctx, `UPDATE hosting h SET status = computed FROM (
			SELECT id, CASE
				WHEN hosting_end_date <= now() THEN 'EXPIRED'
				WHEN hosting_end_date <= now() + (notify_before_days || ' days')::interval THEN 'EXPIRING_SOON'
				ELSE 'ACTIVE' END AS computed
			FROM hosting
			WHERE deleted_at IS NULL AND status IN ('ACTIVE','EXPIRING_SOON','EXPIRED')
		) c
		WHERE h.id = c.id AND h.status <> c.computed`); err != nil {
		w.logger.ErrorContext(ctx, "hosting status refresh failed", "error", err)
		return
	}

	rows, err := w.pool.Query(ctx, `SELECT id, domain, client_name, hosting_end_date,
		notify_before_days, last_notified_at FROM hosting
		WHERE deleted_at IS NULL AND status IN ('ACTIVE','EXPIRING_SOON')`)
	if err != nil {
		w.logger.ErrorContext(ctx, "hosting expiry query failed", "error", err)
		return
	}
	defer rows.Close()

	type entry struct {
		id           int64
		domain       string
		client       string
		end          time.Time
		notifyDays   int
		lastNotified *time.Time
	}
	now := time.Now()
	for rows.Next() {
		var e entry
		var end time.Time
		// last_notified_at is nullable; scan via interface.
		var rawLast any
		if err := rows.Scan(&e.id, &e.domain, &e.client, &end, &e.notifyDays, &rawLast); err != nil {
			w.logger.ErrorContext(ctx, "hosting row scan failed", "error", err)
			continue
		}
		e.end = end
		if t, ok := rawLast.(time.Time); ok {
			e.lastNotified = &t
		}
		daysLeft := int(e.end.Sub(now).Hours() / 24)
		if daysLeft > e.notifyDays {
			continue
		}
		if e.lastNotified != nil && now.Sub(*e.lastNotified) < 24*time.Hour {
			continue
		}
		msg := fmt.Sprintf("Hosting expiry: %s (%s) expires %s — %d day(s) left. Provider record #%d.",
			e.domain, e.client, e.end.Format("02 Jan 2006"), daysLeft, e.id)
		if w.telegram != nil {
			if err := w.telegram.Post(ctx, msg); err != nil {
				w.logger.WarnContext(ctx, "hosting expiry telegram failed", "error", err, "hosting_id", e.id)
			}
		}
		if _, err := w.pool.Exec(ctx, `UPDATE hosting SET last_notified_at = now() WHERE id = $1`, e.id); err != nil {
			w.logger.ErrorContext(ctx, "hosting last_notified stamp failed", "error", err, "hosting_id", e.id)
		}
	}
}

// testimonial mirrors the 09:00 cron: flag orders completed exactly 7 days ago.
func (w *Worker) testimonial(ctx context.Context) {
	rows, err := w.pool.Query(ctx, `SELECT o.id, l.name, l.whatsapp, l.business_name FROM orders o
		JOIN leads l ON l.id = o.lead_id
		WHERE o.status = 'COMPLETED' AND o.deleted_at IS NULL
		AND o.updated_at >= now() - interval '8 days' AND o.updated_at < now() - interval '7 days'`)
	if err != nil {
		w.logger.ErrorContext(ctx, "testimonial query failed", "error", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id       string
			name     string
			whatsapp string
			biz      pgtypeText
		)
		if err := rows.Scan(&id, &name, &whatsapp, &biz); err != nil {
			continue
		}
		_ = name
		if biz.Valid && biz.String != "" {
			_ = biz.String
		}
		// Telegram is a third-party channel: never embed the client's
		// full WhatsApp number or name — order id (traceable) + masked
		// recipient only.
		msg := fmt.Sprintf("Testimonial follow-up: order %s completed 7 days ago — please request a testimonial (client WA %s).", id, maskWA(whatsapp))
		if w.telegram != nil {
			if err := w.telegram.Post(ctx, msg); err != nil {
				w.logger.WarnContext(ctx, "testimonial telegram failed", "error", err, "order", id)
			}
		}
		w.logger.InfoContext(ctx, "testimonial follow-up", "order", id)
	}
}

// staleMilestones mirrors the 10:00 cron: flag READY/IN_REVIEW milestones
// older than 7 days.
func (w *Worker) staleMilestones(ctx context.Context) {
	rows, err := w.pool.Query(ctx, `SELECT m.id, m.title, m.status, m.created_at, o.id, COALESCE(l.business_name, l.name)
		FROM order_milestones m JOIN orders o ON o.id = m.order_id
		JOIN leads l ON l.id = o.lead_id
		WHERE m.status IN ('READY','IN_REVIEW') AND m.created_at < now() - interval '7 days'
		AND o.deleted_at IS NULL AND o.status <> 'COMPLETED'`)
	if err != nil {
		w.logger.ErrorContext(ctx, "stale milestone query failed", "error", err)
		return
	}
	defer rows.Close()
	count := 0
	var lines []string
	for rows.Next() {
		var id int64
		var title, status, orderID, client string
		var created time.Time
		if err := rows.Scan(&id, &title, &status, &created, &orderID, &client); err != nil {
			continue
		}
		days := int(time.Since(created).Hours() / 24)
		lines = append(lines, fmt.Sprintf("- %s: %s (%s, %dd old) order %s", client, title, status, days, orderID))
		count++
	}
	if count == 0 {
		return
	}
	msg := fmt.Sprintf("Stale milestones (%d need attention):\n%s", count, strings.Join(lines, "\n"))
	if w.telegram != nil {
		if err := w.telegram.Post(ctx, msg); err != nil {
			w.logger.WarnContext(ctx, "stale milestones telegram failed", "error", err)
		}
	}
	w.logger.InfoContext(ctx, "stale milestones", "count", count)
}

// backupDB is intentionally a no-op in-process: the canonical backup is
// the scheduled GitHub Actions job (ops/backup.sh → S3/artifact), which
// runs off-Vercel with proper pg_dump tooling. A serverless function
// cannot pg_dump reliably, and a silent local dump that never leaves the
// box is worse than none. Kept on the schedule as a logged reminder so
// the gap stays visible if the external job ever stops.
func (w *Worker) backupDB(ctx context.Context) {
	w.logger.InfoContext(ctx, "backup: in-process dump disabled by design; canonical backup is the scheduled ops/backup.sh job (see ops/BACKUP.md)")
}
