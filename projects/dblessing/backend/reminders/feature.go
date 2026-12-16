// Package reminders generates rent-payment reminders for
// D'Blessing from unpaid invoices.
//
// Design: a stage matrix over days-until-due (H-3 email, H-1 inbox,
// due-date email, H+3 email + staff inbox, H+7 final email + owner
// inbox). Delivery is ledger-first: a dblessing_reminder_sends row
// is claimed under its unique (invoice, stage, channel) key BEFORE
// any send, so re-running the generator can never double-send.
// Email failures retry on later runs (max 3 attempts, then dead);
// unconfigured mailer / disabled preferences record
// skipped_not_configured instead of pretending. Paid invoices
// self-skip (remaining = 0 exits the candidate set entirely).
//
// Triggers: POST /reminders/run (owner + step-up, manual) and the
// scheduled internal job POST /v1/internal/scheduled/dblessing/
// reminders (pg_cron, token-guarded, dark until SCHEDULED_WORKER_TOKEN
// + Vault secrets are set — see ops/schedule-dblessing-reminders.sql).
// Both share generateForTenant; manual runs are always safe to
// repeat because of the ledger.
package reminders

import (
	"context"
	"errors"
	"html"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/davinakmalyasha/agents-proxy/internal/middleware"
	"github.com/davinakmalyasha/agents-proxy/internal/projecthooks"
	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "reminders"

var errRunInProgress = errors.New("reminder run already in progress")

func init() { Register() }

// Register registers the reminders feature.
func Register() {
	features.RegisterProject("dblessing", "property", features.Feature{
		Name:          featureName,
		VerticalSlugs: []string{"property"},
		Routes:        routes,
		Scheduled:     scheduledReminders,
	})
}

func newHandler(deps features.BuilderDeps) *handler {
	return &handler{pool: deps.Pool, auth: deps.Auth, mailer: deps.Mailer, frontendURL: deps.FrontendURL}
}

func routes(r chi.Router, deps features.BuilderDeps) {
	h := newHandler(deps)
	// Agent-tool seam (run_reminders): captured with the real
	// pool+mailer so chat runs deliver identically to dashboard runs.
	projecthooks.DblessingRunReminders = func(ctx context.Context, tenantID string) (projecthooks.ReminderRunSummary, error) {
		s, err := h.generateForTenant(ctx, tenantID, dblshared.AuditActor{Role: "agent"})
		return projecthooks.ReminderRunSummary{
			Examined: s.Examined, Sent: s.Sent, Skipped: s.Skipped, Failed: s.Failed, Dead: s.Dead,
		}, err
	}
	r.Post("/run", h.run)
	r.Get("/", h.listSends)
}

// scheduledReminders is the pg_cron entry (token-guarded at the
// platform edge, tenant validated there). Audit actor is synthetic
// system — scheduled runs have no human session.
func scheduledReminders(deps features.BuilderDeps) features.ScheduledFunc {
	h := newHandler(deps)
	return func(ctx context.Context, tenantID string) (any, error) {
		return h.generateForTenant(ctx, tenantID, dblshared.AuditActor{Role: "system"})
	}
}

type handler struct {
	pool        *pgxpool.Pool
	auth        *authapi.Auth
	mailer      features.Mailer
	frontendURL string
}

type stageDef struct {
	name       string
	threshold  int // send when daysUntilDue <= threshold
	email      bool
	inboxSelf  bool
	inboxStaff bool // all active staff (owner+pegawai)
	inboxOwner bool // owners only
}

var stages = []stageDef{
	{name: "h_minus_3", threshold: 3, email: true},
	{name: "h_minus_1", threshold: 1, inboxSelf: true},
	{name: "due", threshold: 0, email: true},
	{name: "h_plus_3", threshold: -3, email: true, inboxStaff: true},
	{name: "h_plus_7", threshold: -7, email: true, inboxOwner: true},
}

func targetStage(daysUntilDue int) *stageDef {
	var target *stageDef
	for i := range stages {
		if daysUntilDue <= stages[i].threshold {
			target = &stages[i]
		}
	}
	return target
}

var wib *time.Location

func init() {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	wib = loc
}

func todayWIB() time.Time {
	now := time.Now().In(wib)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
}

type runSummary struct {
	Examined int      `json:"examined"`
	Sent     int      `json:"sent"`
	Skipped  int      `json:"skipped"`
	Failed   int      `json:"failed"`
	Dead     int      `json:"dead"`
	Stages   []string `json:"stages_reached,omitempty"`
}

type runReq struct {
	MFACode *string `json:"mfa_code"`
}

func (h *handler) run(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	var req runReq
	if r.ContentLength > 0 {
		if !dblshared.DecodeStrict(w, r, &req) {
			return
		}
	}
	code := ""
	if req.MFACode != nil {
		code = *req.MFACode
	}
	if !h.requireStepUp(w, r, idn, code) {
		return
	}
	summary, err := h.generate(r, idn)
	if err != nil {
		if errors.Is(err, errRunInProgress) {
			dblshared.WriteJSONError(w, http.StatusConflict, "run pengingat sudah berjalan — coba lagi sebentar")
			return
		}
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, summary)
}

func (h *handler) requireStepUp(w http.ResponseWriter, r *http.Request, idn *clientctx.Identity, code string) bool {
	return dblshared.RequireStepUp(h.auth, w, r, idn, code)
}

type invoiceCtx struct {
	invoiceID, userID, email, userName, roomLabel string
	periodStart, dueDate                          string
	remaining                                     int64
	userRemindersEnabled                          bool
}

func (h *handler) generate(r *http.Request, idn *clientctx.Identity) (runSummary, error) {
	rid, _ := r.Context().Value(middleware.CtxRequestID).(string)
	actor := dblshared.AuditActor{
		UserID:    idn.UserID,
		Role:      idn.Role,
		RequestID: rid,
		IP:        requestip.ClientIP(r),
	}
	return h.generateForTenant(r.Context(), idn.TenantID(), actor)
}

// generateForTenant is the shared generator body (manual HTTP run +
// scheduled pg_cron tick). tenantID is pre-validated by both callers.
func (h *handler) generateForTenant(ctx context.Context, tenantID string, actor dblshared.AuditActor) (runSummary, error) {
	today := todayWIB()
	var summary runSummary

	// Serialize whole runs per tenant. Phase B emails happen AFTER
	// the Phase A transaction commits, so a transaction-scoped lock
	// cannot stop a scheduled tick overlapping a manual/agent run
	// from queueing the same claimed ledger rows twice. A
	// session-level try-lock on a dedicated connection is held
	// across both phases (released by the defers at return); a
	// concurrent run fails fast with errRunInProgress instead of
	// double-sending.
	if h.pool != nil {
		conn, err := h.pool.Acquire(ctx)
		if err != nil {
			return summary, err
		}
		defer conn.Release()
		var locked bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtext($1)::bigint)`, "dblessing-reminders:"+tenantID).Scan(&locked); err != nil {
			return summary, err
		}
		if !locked {
			return summary, errRunInProgress
		}
		defer func() {
			_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtext($1)::bigint)`, "dblessing-reminders:"+tenantID)
		}()
	}

	// Phase A: load candidates + settings, claim ledger rows, write
	// inbox notifications — all in one TX per invoice batch run.
	type pendingEmail struct {
		ledgerID string
		inv      invoiceCtx
		stage    stageDef
		attempts int
	}
	var pending []pendingEmail
	var pushJobs []dblshared.PushJob
	var lateFeesApplied int
	var lateFeesTotal int64
	var stageSeen map[string]bool
	var kosName, qrisURL, bankText, waNumber string
	var globalEmailEnabled bool

	err := records.WithTenantTx(ctx, h.pool, tenantID, func(tx pgx.Tx) error {
		// Deadlock retry re-runs this closure: reset accumulators so
		// counters/pending/push jobs never double-count or duplicate.
		summary = runSummary{}
		pending = nil
		pushJobs = nil
		lateFeesApplied, lateFeesTotal = 0, 0
		stageSeen = map[string]bool{}
		var sName, sQRIS, sBank, sWA string
		var sFeeEnabled bool
		var sFeeGrace int
		var sFeeAmount int64
		var sFeePercent float64
		// Absent settings row = schema defaults (reminders enabled),
		// not disabled. Only an explicit false row turns email off.
		sEmail := true
		err := tx.QueryRow(ctx, `
			SELECT COALESCE(kos_name,''), COALESCE(qris_image_url,''), COALESCE(bank_instructions,''),
			       COALESCE(whatsapp,''), reminder_email_enabled,
			       COALESCE(late_fee_enabled,false), COALESCE(late_fee_grace_days,3),
			       COALESCE(late_fee_amount_idr,0), COALESCE(late_fee_percent::float8,0)
			  FROM dblessing_settings WHERE tenant_id = $1`, tenantID).
			Scan(&sName, &sQRIS, &sBank, &sWA, &sEmail, &sFeeEnabled, &sFeeGrace, &sFeeAmount, &sFeePercent)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		kosName, qrisURL, bankText, waNumber, globalEmailEnabled = sName, sQRIS, sBank, sWA, sEmail
		if kosName == "" {
			kosName = "D'Blessing Kost"
		}

		rows, err := tx.Query(ctx, `
			SELECT i.id::text, i.user_id::text, COALESCE(u.email,''), COALESCE(u.full_name,''), i.room_label,
			       i.period_start::text, i.due_date::text, (i.total_idr - i.paid_idr),
			       COALESCE(u.email_reminders_enabled, true)
			  FROM dblessing_invoices i
			  JOIN dblessing_users u ON u.id = i.user_id AND u.tenant_id = i.tenant_id
			 WHERE i.tenant_id = $1 AND i.status = 'issued' AND i.paid_idr < i.total_idr
			   AND i.due_date >= (now() AT TIME ZONE 'Asia/Jakarta')::date - 30
			 ORDER BY i.due_date, i.id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var invoices []invoiceCtx
		for rows.Next() {
			var inv invoiceCtx
			if err := rows.Scan(&inv.invoiceID, &inv.userID, &inv.email, &inv.userName, &inv.roomLabel,
				&inv.periodStart, &inv.dueDate, &inv.remaining, &inv.userRemindersEnabled); err != nil {
				return err
			}
			invoices = append(invoices, inv)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// Staff/owner recipient lists (active sessions only matter
		// insofar as inbox rows exist for them).
		staffIDs, err := queryUserIDs(ctx, tx, tenantID, "IN ('owner','pegawai')")
		if err != nil {
			return err
		}
		ownerIDs, err := queryUserIDs(ctx, tx, tenantID, "= 'owner'")
		if err != nil {
			return err
		}

		// Batch-load state the per-invoice loop would otherwise fetch
		// one query at a time (N+1): invoice items for the late-fee
		// computation and existing reminder ledger rows for the
		// rerun fast path. The per-tenant advisory lock serializes
		// runs, so both snapshots stay valid for this TX.
		var candIDs []string
		for _, inv := range invoices {
			candIDs = append(candIDs, inv.invoiceID)
		}
		type itemState struct {
			rent   int64
			hasFee bool
		}
		itemStates := map[string]itemState{}
		type ledgerState struct {
			id       string
			status   string
			attempts int
		}
		existingLedger := map[string]ledgerState{}
		if len(candIDs) > 0 {
			itemRows, err := tx.Query(ctx, `
				SELECT invoice_id::text,
				       COALESCE(SUM(amount_idr) FILTER (WHERE kind = 'rent'), 0)::bigint,
				       BOOL_OR(kind = 'late_fee')
				  FROM dblessing_invoice_items
				 WHERE tenant_id = $1 AND invoice_id = ANY($2::uuid[])
				 GROUP BY invoice_id`, tenantID, candIDs)
			if err != nil {
				return err
			}
			for itemRows.Next() {
				var id string
				var st itemState
				if err := itemRows.Scan(&id, &st.rent, &st.hasFee); err != nil {
					itemRows.Close()
					return err
				}
				itemStates[id] = st
			}
			if err := itemRows.Err(); err != nil {
				itemRows.Close()
				return err
			}
			itemRows.Close()

			ledgerRows, err := tx.Query(ctx, `
				SELECT id::text, invoice_id::text, stage, channel, status, attempts
				  FROM dblessing_reminder_sends
				 WHERE tenant_id = $1 AND invoice_id = ANY($2::uuid[])`, tenantID, candIDs)
			if err != nil {
				return err
			}
			for ledgerRows.Next() {
				var id, invID, stage, channel, status string
				var attempts int
				if err := ledgerRows.Scan(&id, &invID, &stage, &channel, &status, &attempts); err != nil {
					ledgerRows.Close()
					return err
				}
				existingLedger[invID+"|"+stage+"|"+channel] = ledgerState{id: id, status: status, attempts: attempts}
			}
			if err := ledgerRows.Err(); err != nil {
				ledgerRows.Close()
				return err
			}
			ledgerRows.Close()
		}

		for _, inv := range invoices {
			summary.Examined++
			due, err := time.Parse("2006-01-02", inv.dueDate)
			if err != nil {
				continue
			}
			daysUntilDue := int(due.Sub(today).Hours() / 24)
			st := targetStage(daysUntilDue)
			if st == nil {
				continue
			}
			// Late fee (settings-driven): once an invoice is past
			// due+grace with a balance, attach the configured fee
			// exactly once (fixed amount wins; otherwise percent of
			// the rent subtotal, half-up). The per-tenant run lock
			// above serializes runs, so exists-check + insert cannot
			// double-apply; generation only ever inserts rent items,
			// so no other writer races this INSERT.
			if sFeeEnabled && inv.remaining > 0 && daysUntilDue < -sFeeGrace {
				its := itemStates[inv.invoiceID] // zero value: invoice has no items yet
				if !its.hasFee {
					var fee int64
					if sFeeAmount > 0 {
						fee = sFeeAmount
					} else if sFeePercent > 0 {
						fee = int64(float64(its.rent)*sFeePercent/100 + 0.5)
					}
					if fee > 0 {
						if _, err := tx.Exec(ctx, `
							INSERT INTO dblessing_invoice_items (tenant_id, invoice_id, kind, label, amount_idr)
							VALUES ($1,$2::uuid,'late_fee','Denda keterlambatan',$3)`,
							tenantID, inv.invoiceID, fee); err != nil {
							return err
						}
						var newTotal int64
						if err := tx.QueryRow(ctx, `
							UPDATE dblessing_invoices SET total_idr = total_idr + $3, updated_at = now()
							 WHERE id = $1::uuid AND tenant_id = $2
							 RETURNING total_idr`,
							inv.invoiceID, tenantID, fee).Scan(&newTotal); err != nil {
							return err
						}
						// Per-invoice before/after audit so the late fee
						// is as traceable as every other money mutation
						// (the batch reminder.run row still carries the
						// aggregate counts).
						if err := dblshared.WriteAuditActor(ctx, tx, tenantID, actor, "invoice.late_fee", "invoice", inv.invoiceID,
							map[string]any{"total_idr": newTotal - fee},
							map[string]any{"total_idr": newTotal, "fee_idr": fee, "stage": st.name}); err != nil {
							return err
						}
						inv.remaining += fee
						lateFeesApplied++
						lateFeesTotal += fee
					}
				}
			}
			if !stageSeen[st.name] {
				stageSeen[st.name] = true
				summary.Stages = append(summary.Stages, st.name)
			}

			channels := []string{}
			if st.email {
				channels = append(channels, "email")
			}
			if st.inboxSelf || st.inboxStaff || st.inboxOwner {
				channels = append(channels, "inbox")
			}
			for _, ch := range channels {
				// Claim (or reuse prefetched existing) ledger row.
				var ledgerID, status string
				var attempts int
				fresh := false
				ledgerKey := inv.invoiceID + "|" + st.name + "|" + ch
				if ex, ok := existingLedger[ledgerKey]; ok {
					ledgerID, status, attempts = ex.id, ex.status, ex.attempts
				} else {
					err := tx.QueryRow(ctx, `
						INSERT INTO dblessing_reminder_sends (tenant_id, invoice_id, stage, channel)
						VALUES ($1,$2::uuid,$3,$4)
						ON CONFLICT (tenant_id, invoice_id, stage, channel) DO NOTHING
						RETURNING id::text`, tenantID, inv.invoiceID, st.name, ch).
						Scan(&ledgerID)
					if err == nil {
						fresh = true
					} else if errors.Is(err, pgx.ErrNoRows) {
						// Race fallback (row appeared after the prefetch):
						// fetch its state.
						err = tx.QueryRow(ctx, `
							SELECT id::text, status, attempts FROM dblessing_reminder_sends
							 WHERE tenant_id = $1 AND invoice_id = $2::uuid AND stage = $3 AND channel = $4`,
							tenantID, inv.invoiceID, st.name, ch).Scan(&ledgerID, &status, &attempts)
						if err != nil {
							return err
						}
					} else {
						return err
					}
				}
				if !fresh {
					switch {
					case status == "sent" || status == "dead":
						summary.Skipped++
						continue
					case status == "claimed":
						// Crashed between claim and send in an
						// earlier run: treat as retryable.
					case status == "failed" && attempts >= 3:
						// Persist the terminal transition so the ledger
						// agrees with this summary and later runs skip
						// without recounting.
						if _, err := tx.Exec(ctx, `
							UPDATE dblessing_reminder_sends
							   SET status = 'dead', updated_at = now()
							 WHERE id = $1::uuid AND status = 'failed'`, ledgerID); err != nil {
							return err
						}
						summary.Dead++
						continue
					case status == "failed" || status == "skipped_not_configured":
						// retryable below
					default:
						continue
					}
				}

				if ch == "inbox" {
					// Inbox delivery == writing the notification
					// rows in THIS tx; ledger flips to sent here.
					// Push jobs are collected here and dispatched
					// post-commit (best-effort; inbox is truth).
					type recipient struct {
						uid, url string
						staff    bool
					}
					var recipients []recipient
					if st.inboxSelf {
						recipients = append(recipients, recipient{inv.userID, "/penghuni/pembayaran", false})
					}
					if st.inboxStaff {
						for _, uid := range staffIDs {
							recipients = append(recipients, recipient{uid, "/app/notifikasi", true})
						}
					}
					if st.inboxOwner {
						for _, uid := range ownerIDs {
							recipients = append(recipients, recipient{uid, "/app/notifikasi", true})
						}
					}
					selfTitle, selfBody := inboxCopy(kosName, inv, *st, daysUntilDue, false)
					staffTitle, staffBody := inboxCopy(kosName, inv, *st, daysUntilDue, true)
					for _, rcpt := range recipients {
						title, body := selfTitle, selfBody
						if rcpt.staff {
							title, body = staffTitle, staffBody
						}
						dedupe := "reminder:" + inv.invoiceID + ":" + st.name + ":inbox:" + rcpt.uid
						cmd, err := tx.Exec(ctx, `
							INSERT INTO dblessing_notifications
							  (tenant_id, user_id, kind, title, body, link, dedupe_key)
							VALUES ($1,$2::uuid,'reminder',$3,$4,$5,$6)
							ON CONFLICT (tenant_id, user_id, dedupe_key) WHERE dedupe_key <> '' DO NOTHING`,
							tenantID, rcpt.uid, title, body, rcpt.url, dedupe)
						if err != nil {
							return err
						}
						// Only a freshly inserted row earns a push —
						// retries of an already-delivered inbox row
						// must not re-ping devices.
						if cmd.RowsAffected() > 0 {
							pushJobs = append(pushJobs, dblshared.PushJob{
								UserID: rcpt.uid, Title: title, Body: body, URL: rcpt.url, Tag: dedupe,
							})
						}
					}
					if _, err := tx.Exec(ctx, `
						UPDATE dblessing_reminder_sends
						   SET status = 'sent', attempts = attempts + 1, sent_at = now(), updated_at = now(), error = ''
						 WHERE id = $1::uuid`, ledgerID); err != nil {
						return err
					}
					summary.Sent++
					continue
				}
				// Email channel: queue for phase B (outside TX).
				pending = append(pending, pendingEmail{ledgerID: ledgerID, inv: inv, stage: *st, attempts: attempts})
			}
		}
		return dblshared.WriteAuditActor(ctx, tx, tenantID, actor, "reminder.run", "invoice_batch", today.Format("2006-01-02"),
			nil, map[string]any{"examined": summary.Examined, "pending_email": len(pending), "late_fees_applied": lateFeesApplied, "late_fees_total_idr": lateFeesTotal})
	})
	if err != nil {
		return summary, err
	}

	// Post-commit push dispatch for inbox rows written in Phase A
	// (best-effort; never fails the run).
	if len(pushJobs) > 0 {
		dblshared.DispatchPush(ctx, h.pool, tenantID, pushJobs)
	}

	// Phase B: emails (outside any TX; ledger updates per result).
	// Bounded concurrency (6): sends are independent ledger rows, so
	// parallel delivery is safe and keeps a mass due-date morning
	// inside the scheduled 120s budget.
	results := make([]string, len(pending))
	{
		sem := make(chan struct{}, 6)
		var wg sync.WaitGroup
		for i, pe := range pending {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, pe pendingEmail) {
				defer wg.Done()
				defer func() { <-sem }()
				results[i] = h.deliverEmail(ctx, tenantID, pe.ledgerID, pe.inv, pe.stage, pe.attempts, kosName, qrisURL, bankText, waNumber, globalEmailEnabled)
			}(i, pe)
		}
		wg.Wait()
	}
	for _, summary2 := range results {
		switch summary2 {
		case "sent":
			summary.Sent++
		case "skipped":
			summary.Skipped++
		case "failed":
			summary.Failed++
		case "dead":
			summary.Dead++
		}
	}
	return summary, nil
}

func queryUserIDs(ctx context.Context, tx pgx.Tx, tenantID, roleCond string) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT id::text FROM dblessing_users
		 WHERE tenant_id = $1 AND is_active AND role `+roleCond+` ORDER BY id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// inboxCopy renders recipient-class-aware copy: tenants read about
// their own balance; staff read which tenant is in arrears.
func inboxCopy(kosName string, inv invoiceCtx, st stageDef, daysUntilDue int, staff bool) (string, string) {
	amount := "Rp" + formatMoney(inv.remaining)
	if staff {
		who := inv.userName
		if who == "" {
			who = "Penghuni"
		}
		switch st.name {
		case "h_plus_3":
			return "Tagihan lewat jatuh tempo", who + " · " + inv.roomLabel + " · sisa " + amount + " · jatuh tempo " + inv.dueDate + " — belum lunas. Segera tindak lanjuti."
		case "h_plus_7":
			return "Tagihan lewat jatuh tempo (final)", who + " · " + inv.roomLabel + " · sisa " + amount + " · jatuh tempo " + inv.dueDate + " — masih belum lunas. Perlu tindak lanjut prioritas."
		default:
			return "Pengingat tagihan", who + " · " + inv.roomLabel + " · sisa " + amount + " · jatuh tempo " + inv.dueDate + "."
		}
	}
	switch st.name {
	case "h_minus_1":
		return "Tagihan jatuh tempo besok", "Sisa tagihan " + inv.roomLabel + " sebesar " + amount + " (" + inv.periodStart + ") harus dibayar sebelum " + inv.dueDate + ". Buka halaman Pembayaran untuk detail & cara bayar."
	case "h_plus_3":
		return "Tagihan lewat jatuh tempo", "Sisa tagihan " + inv.roomLabel + " sebesar " + amount + " periode " + inv.periodStart + " belum lunas. Segera selesaikan di halaman Pembayaran."
	case "h_plus_7":
		return "Tagihan lewat jatuh tempo (final)", "Sisa tagihan " + inv.roomLabel + " sebesar " + amount + " periode " + inv.periodStart + " masih belum lunas. Hubungi pengelola bila ada kendala."
	default:
		return "Pengingat tagihan", "Tagihan " + inv.roomLabel + " periode " + inv.periodStart + " sebesar " + amount + "."
	}
}

// deliverEmail attempts one email send and records the outcome.
// Returns sent|skipped|failed|dead for summary accounting.
func (h *handler) deliverEmail(ctx context.Context, tenantID string, ledgerID string, inv invoiceCtx, st stageDef, attempts int, kosName, qrisURL, bankText, waNumber string, globalEnabled bool) string {
	mark := func(status string, providerID, errText string) {
		if err := records.WithTenantTx(ctx, h.pool, tenantID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				UPDATE dblessing_reminder_sends
				   SET status = $2, attempts = attempts + 1, provider_message_id = $3, error = $4,
				       sent_at = CASE WHEN $2 = 'sent' THEN now() ELSE sent_at END, updated_at = now()
				 WHERE id = $1::uuid`, ledgerID, status, providerID, truncate(sanitizeProviderErr(errText), 500))
			return err
		}); err != nil {
			// A failed ledger flip leaves the row retryable and the
			// next run re-sends: log loudly instead of swallowing.
			slog.Error("reminder ledger mark failed", "ledger", ledgerID, "invoice", inv.invoiceID, "status", status, "err", err)
		}
	}
	// Skips never burn send attempts: the reason lands in error so
	// staff can tell global-off / opt-out / no-email / no-mailer /
	// no-payment-channel apart in the ledger.
	markSkipped := func(reason string) {
		if err := records.WithTenantTx(ctx, h.pool, tenantID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				UPDATE dblessing_reminder_sends
				   SET status = 'skipped_not_configured', error = $2, updated_at = now()
				 WHERE id = $1::uuid`, ledgerID, reason)
			return err
		}); err != nil {
			slog.Error("reminder ledger skip-mark failed", "ledger", ledgerID, "err", err)
		}
	}
	if !globalEnabled {
		markSkipped("global_off")
		return "skipped"
	}
	if !inv.userRemindersEnabled {
		markSkipped("user_opt_out")
		return "skipped"
	}
	if inv.email == "" {
		markSkipped("no_email")
		return "skipped"
	}
	if h.mailer == nil || !h.mailer.Configured() {
		markSkipped("mailer_not_configured")
		return "skipped"
	}
	if qrisURL == "" && bankText == "" && waNumber == "" && h.frontendURL == "" {
		// No payment channel and no dashboard link: an amount-only
		// mail is a dead end. Skip honestly until one is configured.
		markSkipped("no_payment_channel")
		return "skipped"
	}
	subject, textBody, htmlBody := composeEmail(kosName, inv, st, qrisURL, bankText, waNumber, h.frontendURL)
	msgID, err := h.mailer.SendEmail(ctx, inv.email, subject, textBody, htmlBody)
	if err != nil {
		slog.Error("reminder email failed", "invoice", inv.invoiceID, "stage", st.name, "err", err)
		next := attempts + 1
		status := "failed"
		result := "failed"
		if next >= 3 {
			status = "dead"
			result = "dead"
		}
		mark(status, "", err.Error())
		return result
	}
	mark("sent", msgID, "")
	return "sent"
}

// sanitizeProviderErr flattens provider error text for the
// staff-visible ledger: single-line, no control characters.
func sanitizeProviderErr(s string) string {
	s = strings.NewReplacer("\n", " ", "\r", " ", "\t", " ").Replace(s)
	return strings.TrimSpace(s)
}

func truncate(s string, max int) string {
	if len(s) > max {
		return s[:max]
	}
	return s
}

func composeEmail(kosName string, inv invoiceCtx, st stageDef, qrisURL, bankText, waNumber, frontendURL string) (string, string, string) {
	subjectPrefix := map[string]string{
		"h_minus_3": "Pengingat tagihan",
		"due":       "Tagihan jatuh tempo hari ini",
		"h_plus_3":  "Tagihan lewat jatuh tempo",
		"h_plus_7":  "Pengingat terakhir tagihan",
	}
	subject := subjectPrefix[st.name] + " " + inv.roomLabel + " — " + kosName
	if strings.HasPrefix(qrisURL, "/") && frontendURL != "" {
		qrisURL = strings.TrimRight(frontendURL, "/") + qrisURL
	}
	cta := ""
	if frontendURL != "" {
		cta = strings.TrimRight(frontendURL, "/") + "/penghuni/pembayaran"
	}
	var textB strings.Builder
	textB.WriteString("Halo,\n\n")
	textB.WriteString("Tagihan " + kosName + " untuk " + inv.roomLabel + " periode " + inv.periodStart + ".\n")
	textB.WriteString("Sisa yang harus dibayar: Rp" + formatMoney(inv.remaining) + "\n")
	textB.WriteString("Jatuh tempo: " + inv.dueDate + "\n\n")
	if qrisURL != "" {
		textB.WriteString("Bayar via QRIS (gambar): " + qrisURL + "\n")
		textB.WriteString("Ketik nominal PERSIS sebesar sisa tagihan.\n\n")
	}
	if bankText != "" {
		textB.WriteString("Atau transfer bank:\n" + bankText + "\n\n")
	}
	if cta != "" {
		textB.WriteString("Lihat tagihan & unggah bukti: " + cta + "\n\n")
	}
	if waNumber != "" {
		textB.WriteString("Konfirmasi ke WhatsApp pengelola: " + waNumber + "\n\n")
	}
	textB.WriteString("Email ini dikirim otomatis. Kamu bisa mematikan pengingat email di halaman Profil portal penghuni.\n")

	var htmlB strings.Builder
	htmlB.WriteString("<div style=\"font-family:sans-serif;max-width:560px\">")
	htmlB.WriteString("<h2>" + html.EscapeString(kosName) + "</h2>")
	htmlB.WriteString("<p>Tagihan <strong>" + html.EscapeString(inv.roomLabel) + "</strong> periode " + html.EscapeString(inv.periodStart) + ".</p>")
	htmlB.WriteString("<p>Sisa yang harus dibayar: <strong>Rp" + formatMoney(inv.remaining) + "</strong><br>Jatuh tempo: " + html.EscapeString(inv.dueDate) + "</p>")
	if qrisURL != "" {
		htmlB.WriteString("<p>Bayar via QRIS — ketik nominal <strong>persis</strong> sebesar sisa tagihan:</p>")
		htmlB.WriteString("<img src=\"" + html.EscapeString(qrisURL) + "\" alt=\"QRIS\" style=\"width:220px;height:auto\">")
	}
	if bankText != "" {
		htmlB.WriteString("<p>Atau transfer bank:</p><pre style=\"white-space:pre-wrap\">" + html.EscapeString(bankText) + "</pre>")
	}
	if cta != "" {
		htmlB.WriteString("<p><a href=\"" + html.EscapeString(cta) + "\">Lihat tagihan &amp; unggah bukti</a></p>")
	}
	if waNumber != "" {
		htmlB.WriteString("<p>Konfirmasi ke WhatsApp pengelola: " + html.EscapeString(waNumber) + "</p>")
	}
	htmlB.WriteString("<p style=\"color:#666;font-size:12px\">Email ini dikirim otomatis. Kamu bisa mematikan pengingat email di halaman Profil portal penghuni.</p>")
	htmlB.WriteString("</div>")
	return subject, textB.String(), htmlB.String()
}

func formatMoney(v int64) string {
	s := strconv.FormatInt(v, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, '.')
		}
		out = append(out, c)
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}

/* ------------------------------ ledger list ------------------------------ */

type sendResp struct {
	ID                string  `json:"id"`
	InvoiceID         string  `json:"invoice_id"`
	RoomLabel         string  `json:"room_label"`
	Stage             string  `json:"stage"`
	Channel           string  `json:"channel"`
	Status            string  `json:"status"`
	Attempts          int     `json:"attempts"`
	ProviderMessageID string  `json:"provider_message_id"`
	Error             string  `json:"error"`
	SentAt            *string `json:"sent_at"`
	CreatedAt         string  `json:"created_at"`
}

func (h *handler) listSends(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	limit, err := records.ParseLimit(r)
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid limit")
		return
	}
	offset := 0
	if s := strings.TrimSpace(r.URL.Query().Get("offset")); s != "" {
		offset, err = strconv.Atoi(s)
		if err != nil || offset < 0 || offset > 1_000_000 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid offset")
			return
		}
	}
	where := "s.tenant_id = $1"
	args := []any{idn.TenantID()}
	idx := 2
	if st := strings.TrimSpace(r.URL.Query().Get("status")); st != "" {
		switch st {
		case "claimed", "sent", "failed", "skipped_not_configured", "dead":
			where += " AND s.status = $" + strconv.Itoa(idx)
			args = append(args, st)
			idx++
		default:
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status filter")
			return
		}
	}
	countArgs := append([]any{}, args...)
	listSQL := `SELECT s.id::text, s.invoice_id::text, i.room_label, s.stage, s.channel, s.status,
		s.attempts, s.provider_message_id, s.error, s.sent_at, s.created_at
		FROM dblessing_reminder_sends s
		JOIN dblessing_invoices i ON i.id = s.invoice_id AND i.tenant_id = s.tenant_id
		WHERE ` + where + ` ORDER BY s.created_at DESC, s.id DESC LIMIT $` + strconv.Itoa(idx) +
		" OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []sendResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(), `
			SELECT COUNT(*) FROM dblessing_reminder_sends s
			JOIN dblessing_invoices i ON i.id = s.invoice_id AND i.tenant_id = s.tenant_id
			WHERE `+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sr sendResp
			var sentAt *time.Time
			var createdAt time.Time
			if err := rows.Scan(&sr.ID, &sr.InvoiceID, &sr.RoomLabel, &sr.Stage, &sr.Channel,
				&sr.Status, &sr.Attempts, &sr.ProviderMessageID, &sr.Error, &sentAt, &createdAt); err != nil {
				return err
			}
			if sentAt != nil {
				s := sentAt.UTC().Format(time.RFC3339)
				sr.SentAt = &s
			}
			sr.CreatedAt = createdAt.UTC().Format(time.RFC3339)
			items = append(items, sr)
		}
		return rows.Err()
	})
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, map[string]any{
		"items": items, "total": total, "limit": limit, "offset": offset, "has_more": offset+len(items) < total,
	})
}
