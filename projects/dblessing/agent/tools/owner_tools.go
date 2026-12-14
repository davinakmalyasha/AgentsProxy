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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() {
	agentstools.Register("dblessing", "generate_monthly_invoices", generateMonthlyInvoicesTool)
	agentstools.Register("dblessing", "confirm_payment_claim", confirmPaymentClaimTool)
	agentstools.Register("dblessing", "set_reminder", setReminderTool)
}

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
				return "error: period_start/period_end must be YYYY-MM-DD with end >= start"
			}
			offset := 0
			if p.DueDateOffsetDays != nil {
				if *p.DueDateOffsetDays < 0 || *p.DueDateOffsetDays > 28 {
					return "error: due_date_offset_days must be 0..28"
				}
				offset = *p.DueDateOffsetDays
			}
			due := start.AddDate(0, 0, offset)
			periodDays := int(end.Sub(start).Hours()/24) + 1

			generated, skipped := 0, 0
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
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
					if days <= 0 {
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
				}
				return writeAgentAudit(ctx, tx, tenantID, "invoice.generate_agent", "invoice_batch", start.Format("2006-01-02"),
					map[string]any{"generated": generated, "skipped": skipped})
			})
			if err != nil {
				slog.Error("generate_monthly_invoices failed", "tenant", tenantID, "err", err)
				return "error: gagal membuat tagihan"
			}
			return fmt.Sprintf("periode %s..%s: %d tagihan dibuat, %d dilewati (sudah ada)", start.Format("2006-01-02"), end.Format("2006-01-02"), generated, skipped)
		},
	}
}

// confirmPaymentClaimTool approves a pending tenant claim.
// Staff tier (pegawai+owner), same as the HTTP approve endpoint.
// Rechecks outstanding under the invoice lock, like the HTTP path.
func confirmPaymentClaimTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "confirm_payment_claim",
		Description: "Menyetujui klaim pembayaran penghuni yang pending (payment_id dari daftar klaim). " +
			"Memvalidasi ulang sisa tagihan di server sebelum mengonfirmasi.",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"payment_id":{"type":"string","description":"UUID pembayaran pending"}
		},"required":["payment_id"]}`),
		Mutating: true,
		Roles:    map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				PaymentID string `json:"payment_id"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.PaymentID) == "" {
				return "error: payment_id required"
			}
			var result string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var invoiceID string
				var amount int64
				if err := tx.QueryRow(ctx, `
					SELECT invoice_id::text, amount_idr FROM dblessing_payments
					 WHERE id = $1::uuid AND tenant_id = $2`, p.PaymentID, tenantID).Scan(&invoiceID, &amount); err != nil {
					return err
				}
				var total, paid int64
				var invStatus string
				if err := tx.QueryRow(ctx, `
					SELECT total_idr, paid_idr, status FROM dblessing_invoices
					 WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
					invoiceID, tenantID).Scan(&total, &paid, &invStatus); err != nil {
					return err
				}
				if invStatus == "void" {
					return errStr("invoice is void")
				}
				var status string
				if err := tx.QueryRow(ctx, `
					SELECT status FROM dblessing_payments WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
					p.PaymentID, tenantID).Scan(&status); err != nil {
					return err
				}
				if status != "pending" {
					return errStr("payment is not pending")
				}
				if amount > total-paid {
					return errStr(fmt.Sprintf("amount exceeds remaining balance Rp%d", total-paid))
				}
				if _, err := tx.Exec(ctx, `
					UPDATE dblessing_payments
					   SET status = 'confirmed', confirmed_by = 'agent:confirm_payment_claim', confirmed_at = now(), updated_at = now()
					 WHERE id = $1::uuid AND tenant_id = $2`, p.PaymentID, tenantID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					UPDATE dblessing_invoices SET paid_idr = paid_idr + $3, updated_at = now()
					 WHERE id = $1::uuid AND tenant_id = $2`, invoiceID, tenantID, amount); err != nil {
					return err
				}
				if err := writeAgentAudit(ctx, tx, tenantID, "payment.approve_agent", "payment", p.PaymentID,
					map[string]any{"invoice_id": invoiceID, "amount_idr": amount}); err != nil {
					return err
				}
				result = fmt.Sprintf("klaim %s disetujui. Sisa tagihan sekarang Rp%d", p.PaymentID, total-paid-amount)
				return nil
			})
			if err != nil {
				if msg := errStrMsg(err); msg != "" {
					return "error: " + msg
				}
				slog.Error("confirm_payment_claim failed", "tenant", tenantID, "err", err)
				return "error: gagal menyetujui klaim"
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
				return "error: enabled (boolean) required"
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
				return "pengingat email diaktifkan untuk seluruh kos"
			}
			return "pengingat email dinonaktifkan untuk seluruh kos"
		},
	}
}
