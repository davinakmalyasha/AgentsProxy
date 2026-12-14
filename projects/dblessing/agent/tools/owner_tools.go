package dblessingkost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/davinakmalyasha/agents-proxy/internal/projecthooks"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() {
	agentstools.Register("dblessing", "generate_monthly_invoices", generateMonthlyInvoicesTool)
	agentstools.Register("dblessing", "confirm_payment_claim", confirmPaymentClaimTool)
	agentstools.Register("dblessing", "decline_payment_claim", declinePaymentClaimTool)
	agentstools.Register("dblessing", "list_pending_claims", listPendingClaimsTool)
	agentstools.Register("dblessing", "set_reminder", setReminderTool)
	agentstools.Register("dblessing", "run_reminders", runRemindersTool)
}

// runRemindersTool runs the reminder generator now (owner tier,
// mirroring POST /reminders/run). The engine (pool+mailer) is
// captured by the reminders feature into projecthooks at router
// build; the ledger makes re-runs safe.
func runRemindersTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name:        "run_reminders",
		Description: "Menjalankan generator pengingat tagihan sekarang untuk seluruh kos (owner). Mengirim email/notifikasi yang jatuh tempo hari ini; aman diulang (ledger mencegah kirim ganda).",
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
		Mutating:    true,
		Roles:       map[string]bool{"pegawai": false, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			hook := projecthooks.DblessingRunReminders
			if hook == nil {
				return "error: generator pengingat tidak tersedia dari chat saat ini — gunakan halaman Pembayaran di dashboard"
			}
			s, err := hook(ctx, tenantID)
			if err != nil {
				slog.Error("run_reminders failed", "tenant", tenantID, "err", err)
				return "error: gagal menjalankan pengingat"
			}
			return fmt.Sprintf("pengingat dijalankan: %d terkirim, %d dilewati, %d gagal, %d mati (dari %d tagihan diperiksa)",
				s.Sent, s.Skipped, s.Failed, s.Dead, s.Examined)
		},
	}
}

// maxGeneratePeriodDays bounds bulk generation to a monthly-ish
// window (the pro-rata formula divides by period length, so an
// absurd range produces nonsense amounts). Mirrors the HTTP cap.
const maxGeneratePeriodDays = 62

// generateMonthlyInvoicesTool bulk-creates one period of invoices
// for all overlapping active leases, idempotently (live-period
// unique index). Owner tier only (pegawai explicitly denied).
func generateMonthlyInvoicesTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "generate_monthly_invoices",
		Description: "Membuat tagihan satu periode untuk semua sewa aktif (idempoten: periode yang sudah ada dilewati). " +
			"Owner only. Periode dalam format YYYY-MM-DD (awal & akhir).",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"period_start":{"type":"string","description":"YYYY-MM-DD"},
			"period_end":{"type":"string","description":"YYYY-MM-DD"},
			"due_date_offset_days":{"type":"integer","minimum":0,"maximum":28}
		},"required":["period_start","period_end"]}`),
		Mutating: true,
		Roles:    map[string]bool{"pegawai": false, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				PeriodStart       string `json:"period_start"`
				PeriodEnd         string `json:"period_end"`
				DueDateOffsetDays *int   `json:"due_date_offset_days"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: invalid arguments"
			}
			start, err1 := time.Parse("2006-01-02", strings.TrimSpace(p.PeriodStart))
			end, err2 := time.Parse("2006-01-02", strings.TrimSpace(p.PeriodEnd))
			if err1 != nil || err2 != nil || end.Before(start) {
				return "error: period_start/period_end harus YYYY-MM-DD dengan akhir >= awal"
			}
			offset := 0
			if p.DueDateOffsetDays != nil {
				if *p.DueDateOffsetDays < 0 || *p.DueDateOffsetDays > 28 {
					return "error: due_date_offset_days harus 0..28"
				}
				offset = *p.DueDateOffsetDays
			}
			due := start.AddDate(0, 0, offset)
			periodDays := int(end.Sub(start).Hours()/24) + 1
			if periodDays > maxGeneratePeriodDays {
				return fmt.Sprintf("error: periode terlalu panjang (%d hari, maks %d) — buat per bulan", periodDays, maxGeneratePeriodDays)
			}

			generated, skipped := 0, 0
			var generatedIDs []string
			var generatedTotal int64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				// Reset inside the closure: a deadlock retry re-runs
				// it and must not double-count.
				generated, skipped = 0, 0
				generatedIDs = nil
				generatedTotal = 0
				rows, err := tx.Query(ctx, `
					SELECT l.id::text, l.user_id::text, l.start_date, l.end_date, l.monthly_rent_idr,
					       ('Lt.' || r.floor::text || ' · ' || r.room_number)
					  FROM dblessing_leases l
					  JOIN dblessing_rooms r ON r.id = l.room_id AND r.tenant_id = l.tenant_id
					 WHERE l.tenant_id = $1 AND l.status = 'active'
					   AND l.start_date <= $3::date AND (l.end_date IS NULL OR l.end_date >= $2::date)
					 ORDER BY l.id`, tenantID, start.Format("2006-01-02"), end.Format("2006-01-02"))
				if err != nil {
					return err
				}
				defer rows.Close()
				type leaseRow struct {
					id, userID, label string
					start             time.Time
					end               *time.Time
					rent              int64
				}
				var leases []leaseRow
				for rows.Next() {
					var lr leaseRow
					if err := rows.Scan(&lr.id, &lr.userID, &lr.start, &lr.end, &lr.rent, &lr.label); err != nil {
						return err
					}
					leases = append(leases, lr)
				}
				if err := rows.Err(); err != nil {
					return err
				}
				for _, lr := range leases {
					overlapStart := lr.start
					if start.After(overlapStart) {
						overlapStart = start
					}
					overlapEnd := end
					if lr.end != nil && lr.end.Before(overlapEnd) {
						overlapEnd = *lr.end
					}
					days := int(overlapEnd.Sub(overlapStart).Hours()/24) + 1
					if days <= 0 || lr.rent <= 0 {
						skipped++
						continue
					}
					amount := (lr.rent*int64(days)*2 + int64(periodDays)) / (2 * int64(periodDays))
					var invID string
					err := tx.QueryRow(ctx, `
						INSERT INTO dblessing_invoices
						  (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, generated_by)
						VALUES ($1,$2::uuid,$3::uuid,$4,$5::date,$6::date,$7::date,$8,'agent:generate_monthly_invoices')
						ON CONFLICT (tenant_id, lease_id, period_start) WHERE status = 'issued' DO NOTHING
						RETURNING id::text`,
						tenantID, lr.id, lr.userID, lr.label,
						start.Format("2006-01-02"), end.Format("2006-01-02"), due.Format("2006-01-02"), amount).Scan(&invID)
					if errors.Is(err, pgx.ErrNoRows) {
						skipped++
						continue
					}
					if err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `
						INSERT INTO dblessing_invoice_items (tenant_id, invoice_id, kind, label, amount_idr)
						VALUES ($1,$2::uuid,'rent',$3,$4)`,
						tenantID, invID, "Sewa "+lr.label, amount); err != nil {
						return err
					}
					generated++
					generatedIDs = append(generatedIDs, invID)
					generatedTotal += amount
				}
				return writeAgentAudit(ctx, tx, tenantID, "invoice.generate_agent", "invoice_batch", start.Format("2006-01-02"),
					map[string]any{"generated": generated, "skipped": skipped, "invoice_ids": generatedIDs, "total_idr": generatedTotal, "due_date": due.Format("2006-01-02")})
			})
			if err != nil {
				slog.Error("generate_monthly_invoices failed", "tenant", tenantID, "err", err)
				return "error: gagal membuat tagihan"
			}
			return fmt.Sprintf("periode %s s.d. %s (jatuh tempo %s): %d tagihan dibuat (%s), %d dilewati (sudah ada). Penghuni belum dikirimi apa-apa dari tindakan ini.",
				start.Format("2006-01-02"), end.Format("2006-01-02"), due.Format("2006-01-02"), generated, formatIDR(generatedTotal), skipped)
		},
	}
}

// confirmPaymentClaimTool approves a pending tenant claim.
// Staff tier (pegawai+owner), same as the HTTP approve endpoint.
// Rechecks outstanding under the invoice lock, like the HTTP path.
func confirmPaymentClaimTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "confirm_payment_claim",
		Description: "Menyetujui klaim pembayaran penghuni yang pending (payment_id dari list_pending_claims). " +
			"Memvalidasi ulang sisa tagihan di server sebelum mengonfirmasi. Konfirmasi dulu nominal+pembayar ke pengguna.",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"payment_id":{"type":"string","description":"UUID pembayaran pending"}
		},"required":["payment_id"]}`),
		Mutating: true,
		Roles:    map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				PaymentID string `json:"payment_id"`
			}
			if err := json.Unmarshal(args, &p); err != nil || !validUUIDStr(p.PaymentID) {
				return "error: payment_id (UUID) wajib"
			}
			var result string
			var notifyUID, notifyTag string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				// Unlocked read only locates the invoice; amount and
				// status are re-read under lock below (no TOCTOU on
				// the values the money math actually uses).
				var invoiceID string
				if err := tx.QueryRow(ctx, `
					SELECT invoice_id::text FROM dblessing_payments
					 WHERE id = $1::uuid AND tenant_id = $2`, p.PaymentID, tenantID).Scan(&invoiceID); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return errStr("klaim pembayaran tidak ditemukan")
					}
					return err
				}
				var total, paid int64
				var invStatus, invUser string
				if err := tx.QueryRow(ctx, `
					SELECT total_idr, paid_idr, status, user_id::text FROM dblessing_invoices
					 WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
					invoiceID, tenantID).Scan(&total, &paid, &invStatus, &invUser); err != nil {
					return err
				}
				if invStatus == "void" {
					return errStr("tagihan sudah dibatalkan (void)")
				}
				var lockedInvoice string
				var amount int64
				var status string
				var payerID *string
				if err := tx.QueryRow(ctx, `
					SELECT invoice_id::text, amount_idr, status, payer_user_id::text FROM dblessing_payments
					 WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
					p.PaymentID, tenantID).Scan(&lockedInvoice, &amount, &status, &payerID); err != nil {
					return err
				}
				if status != "pending" {
					return errStr("klaim sudah tidak pending (mungkin sudah diproses)")
				}
				if amount > total-paid {
					return errStr(fmt.Sprintf("melebihi sisa tagihan %s — klaim ini perlu ditolak di dashboard", formatIDR(total-paid)))
				}
				if _, err := tx.Exec(ctx, `
					UPDATE dblessing_payments
					   SET status = 'confirmed', confirmed_by = 'agent:confirm_payment_claim', confirmed_at = now(), updated_at = now(),
					       paid_after_idr = $3
					 WHERE id = $1::uuid AND tenant_id = $2`, p.PaymentID, tenantID, paid+amount); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					UPDATE dblessing_invoices SET paid_idr = paid_idr + $3, updated_at = now()
					 WHERE id = $1::uuid AND tenant_id = $2`, invoiceID, tenantID, amount); err != nil {
					return err
				}
				notifyUID = invUser
				if payerID != nil && *payerID != "" {
					notifyUID = *payerID
				}
				notifyTag = "payment:" + p.PaymentID + ":approved"
				notifyBody := fmt.Sprintf("Pembayaran %s untuk tagihan ini telah dikonfirmasi. Terima kasih!", formatIDR(amount))
				if err := dblshared.InsertNotification(ctx, tx, tenantID, notifyUID, "payment",
					"Pembayaran dikonfirmasi", notifyBody, "/penghuni/pembayaran", notifyTag); err != nil {
					return err
				}
				if err := writeAgentAudit(ctx, tx, tenantID, "payment.approve_agent", "payment", p.PaymentID,
					map[string]any{"invoice_id": invoiceID, "amount_idr": amount}); err != nil {
					return err
				}
				result = fmt.Sprintf("klaim %s sebesar %s disetujui. Sisa tagihan sekarang %s", p.PaymentID, formatIDR(amount), formatIDR(total-paid-amount))
				return nil
			})
			if err != nil {
				if msg := errStrMsg(err); msg != "" {
					return "error: " + msg
				}
				slog.Error("confirm_payment_claim failed", "tenant", tenantID, "err", err)
				return "error: gagal menyetujui klaim"
			}
			if notifyUID != "" {
				dblshared.DispatchPush(ctx, pool, tenantID, []dblshared.PushJob{{
					UserID: notifyUID, Title: "Pembayaran dikonfirmasi",
					Body: "Pembayaran Anda telah dikonfirmasi. Buka portal untuk detail.",
					URL:  "/penghuni/pembayaran", Tag: notifyTag,
				}})
			}
			return result
		},
	}
}

// listPendingClaimsTool lists pending tenant payment claims — the
// discovery step confirm/decline need. Staff tier.
func listPendingClaimsTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "list_pending_claims",
		Description: "Daftar klaim pembayaran penghuni yang masih pending (menunggu persetujuan), terlama dulu: " +
			"pembayar, kamar, nominal, metode, bukti ada/tidak. Gunakan sebelum confirm_payment_claim/decline_payment_claim.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":50}}}`),
		Roles:      map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Limit *int `json:"limit"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &p); err != nil {
					return "error: argumen tidak valid"
				}
			}
			limit := 20
			if p.Limit != nil {
				if *p.Limit < 1 || *p.Limit > 50 {
					return "error: limit harus 1..50"
				}
				limit = *p.Limit
			}
			var lines []string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				rows, err := tx.Query(ctx, `
					SELECT p.id::text, u.full_name, i.room_label, p.amount_idr, p.method,
					       p.created_at::date::text, (p.proof_document_id IS NOT NULL)
					  FROM dblessing_payments p
					  JOIN dblessing_invoices i ON i.id = p.invoice_id AND i.tenant_id = p.tenant_id
					  JOIN dblessing_users u ON u.id = i.user_id AND u.tenant_id = i.tenant_id
					 WHERE p.tenant_id = $1 AND p.status = 'pending'
					 ORDER BY p.created_at ASC, p.id ASC LIMIT $2`, tenantID, limit)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var payID, name, label, method, created string
					var amount int64
					var hasProof bool
					if err := rows.Scan(&payID, &name, &label, &amount, &method, &created, &hasProof); err != nil {
						return err
					}
					proof := "tanpa bukti"
					if hasProof {
						proof = "ada bukti"
					}
					lines = append(lines, fmt.Sprintf("%s · %s · %s via %s · klaim %s · %s · payment %s",
						name, label, formatIDR(amount), methodLabelID(method), created, proof, payID))
				}
				return rows.Err()
			})
			if err != nil {
				slog.Error("list_pending_claims failed", "tenant", tenantID, "err", err)
				return "error: gagal mengambil daftar klaim"
			}
			if len(lines) == 0 {
				return "tidak ada klaim pending"
			}
			return strings.Join(lines, "\n")
		},
	}
}

// declinePaymentClaimTool declines a pending tenant claim with a
// required reason (staff tier; mirrors HTTP payment.decline).
func declinePaymentClaimTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "decline_payment_claim",
		Description: "Menolak klaim pembayaran penghuni yang pending dengan alasan wajib. " +
			"Konfirmasi dulu ke pengguna sebelum menolak.",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"payment_id":{"type":"string","description":"UUID pembayaran pending"},
			"reason":{"type":"string","maxLength":1000,"description":"Alasan penolakan (wajib)"}
		},"required":["payment_id","reason"]}`),
		Mutating: true,
		Roles:    map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				PaymentID string `json:"payment_id"`
				Reason    string `json:"reason"`
			}
			if err := json.Unmarshal(args, &p); err != nil || !validUUIDStr(p.PaymentID) {
				return "error: payment_id (UUID) wajib"
			}
			reason := strings.TrimSpace(p.Reason)
			if reason == "" || len(reason) > 1000 {
				return "error: reason wajib (maks 1000 karakter)"
			}
			var result string
			var notifyUID, notifyTag string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var status string
				var payerID *string
				if err := tx.QueryRow(ctx, `
					SELECT status, payer_user_id::text FROM dblessing_payments
					 WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
					p.PaymentID, tenantID).Scan(&status, &payerID); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return errStr("klaim pembayaran tidak ditemukan")
					}
					return err
				}
				if status != "pending" {
					return errStr("klaim sudah tidak pending (mungkin sudah diproses)")
				}
				if _, err := tx.Exec(ctx, `
					UPDATE dblessing_payments
					   SET status = 'declined', declined_reason = $3,
					       confirmed_by = 'agent:decline_payment_claim', updated_at = now()
					 WHERE id = $1::uuid AND tenant_id = $2`, p.PaymentID, tenantID, reason); err != nil {
					return err
				}
				if payerID != nil && *payerID != "" {
					notifyUID = *payerID
					notifyTag = "payment:" + p.PaymentID + ":declined"
					body := fmt.Sprintf("Klaim pembayaran Anda ditolak: %s. Hubungi pengelola bila ada pertanyaan.", reason)
					if err := dblshared.InsertNotification(ctx, tx, tenantID, notifyUID, "payment",
						"Klaim pembayaran ditolak", body, "/penghuni/pembayaran", notifyTag); err != nil {
						return err
					}
				}
				if err := writeAgentAudit(ctx, tx, tenantID, "payment.decline_agent", "payment", p.PaymentID,
					map[string]any{"reason": reason}); err != nil {
					return err
				}
				result = "klaim " + p.PaymentID + " ditolak: " + reason
				return nil
			})
			if err != nil {
				if msg := errStrMsg(err); msg != "" {
					return "error: " + msg
				}
				slog.Error("decline_payment_claim failed", "tenant", tenantID, "err", err)
				return "error: gagal menolak klaim"
			}
			if notifyUID != "" {
				dblshared.DispatchPush(ctx, pool, tenantID, []dblshared.PushJob{{
					UserID: notifyUID, Title: "Klaim pembayaran ditolak",
					Body: "Klaim pembayaran Anda ditolak. Buka portal untuk detail.",
					URL:  "/penghuni/pembayaran", Tag: notifyTag,
				}})
			}
			return result
		},
	}
}

// setReminderTool toggles kos-wide reminder email sending. Owner
// tier only (explicit pegawai deny; owner always sees the tool).
func setReminderTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name:        "set_reminder",
		Description: "Mengaktifkan/menonaktifkan pengiriman pengingat email tagihan untuk seluruh kos (owner).",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"enabled":{"type":"boolean"}},"required":["enabled"]}`),
		Mutating:    true,
		Roles:       map[string]bool{"pegawai": false, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Enabled *bool `json:"enabled"`
			}
			if err := json.Unmarshal(args, &p); err != nil || p.Enabled == nil {
				return "error: enabled (true/false) wajib"
			}
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `
					INSERT INTO dblessing_settings (tenant_id, reminder_email_enabled)
					VALUES ($1,$2)
					ON CONFLICT (tenant_id) DO UPDATE SET reminder_email_enabled = EXCLUDED.reminder_email_enabled, updated_at = now()`,
					tenantID, *p.Enabled); err != nil {
					return err
				}
				return writeAgentAudit(ctx, tx, tenantID, "settings.reminder_agent", "settings", tenantID,
					map[string]any{"reminder_email_enabled": *p.Enabled})
			})
			if err != nil {
				slog.Error("set_reminder failed", "tenant", tenantID, "err", err)
				return "error: gagal mengubah pengaturan pengingat"
			}
			if *p.Enabled {
				return "pengingat email diaktifkan untuk seluruh kos (penghuni yang menonaktifkan pengingat di profilnya tetap tidak dikirimi; berlaku mulai pengiriman berikutnya)"
			}
			return "pengingat email dinonaktifkan untuk seluruh kos"
		},
	}
}
