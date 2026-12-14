package dblessingkost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() {
	agentstools.Register("dblessing", "list_tenants_due", listTenantsDueTool)
	agentstools.Register("dblessing", "get_invoice", getInvoiceTool)
}

// listTenantsDueTool lists unpaid/partial invoices ordered by due
// date (most overdue first) with remaining balances — the staff
// morning briefing source. Optional filters: room_label substring,
// period range (YYYY-MM-DD). Read-only; staff tiers.
func listTenantsDueTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "list_tenants_due",
		Description: "Daftar tagihan belum lunas (belum bayar/sebagian) terurut jatuh tempo terlama dulu, " +
			"dengan sisa tagihan. Gunakan untuk pertanyaan 'siapa yang belum bayar'. " +
			"Filter opsional: room_label (cth '101'), period_start/period_end (YYYY-MM-DD) untuk satu periode.",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"limit":{"type":"integer","minimum":1,"maximum":50,"description":"Maks baris (default 20)"},
			"room_label":{"type":"string","description":"Sebagian label kamar/nomor kamar, cth '101'"},
			"period_start":{"type":"string","description":"YYYY-MM-DD awal periode tagihan"},
			"period_end":{"type":"string","description":"YYYY-MM-DD akhir periode tagihan"}
		}}`),
		Roles: map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Limit       *int   `json:"limit"`
				RoomLabel   string `json:"room_label"`
				PeriodStart string `json:"period_start"`
				PeriodEnd   string `json:"period_end"`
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
			room := strings.TrimSpace(p.RoomLabel)
			// Period filter: both bounds or neither (a half-open
			// range is a model guessing mistake — reject loudly).
			hasPeriod := strings.TrimSpace(p.PeriodStart) != "" || strings.TrimSpace(p.PeriodEnd) != ""
			if hasPeriod && (strings.TrimSpace(p.PeriodStart) == "" || strings.TrimSpace(p.PeriodEnd) == "") {
				return "error: period_start dan period_end harus diisi bersamaan (YYYY-MM-DD)"
			}

			var lines []string
			var totalRemaining int64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				rows, err := tx.Query(ctx, `
					SELECT u.full_name, i.room_label, i.period_start::text, i.due_date::text,
					       i.total_idr, i.paid_idr, i.id::text,
					       CASE WHEN i.due_date < (now() AT TIME ZONE 'Asia/Jakarta')::date THEN 'JATUH TEMPO'
					            WHEN i.paid_idr > 0 THEN 'SEBAGIAN' ELSE 'BELUM BAYAR' END
					  FROM dblessing_invoices i
					  JOIN dblessing_users u ON u.id = i.user_id AND u.tenant_id = i.tenant_id
					 WHERE i.tenant_id = $1 AND i.status = 'issued' AND i.paid_idr < i.total_idr
					   AND ($2 = '' OR i.room_label ILIKE '%' || $2 || '%')
					   AND (NOT $3::boolean OR (i.period_start >= NULLIF($4,'')::date AND i.period_end <= NULLIF($5,'')::date))
					 ORDER BY i.due_date ASC, i.id ASC LIMIT $6`,
					tenantID, room, hasPeriod,
					strings.TrimSpace(p.PeriodStart), strings.TrimSpace(p.PeriodEnd), limit)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var name, label, period, due, invID, statusLabel string
					var total, paid int64
					if err := rows.Scan(&name, &label, &period, &due, &total, &paid, &invID, &statusLabel); err != nil {
						return err
					}
					remaining := total - paid
					totalRemaining += remaining
					lines = append(lines, fmt.Sprintf("%s · %s · periode %s · jatuh tempo %s · total %s · terbayar %s · sisa %s · %s · invoice %s",
						name, label, period, due, formatIDR(total), formatIDR(paid), formatIDR(remaining), statusLabel, invID))
				}
				return rows.Err()
			})
			if err != nil {
				slog.Error("list_tenants_due failed", "tenant", tenantID, "err", err)
				return "error: gagal mengambil data tagihan"
			}
			if len(lines) == 0 {
				return "tidak ada tagihan belum lunas"
			}
			lines = append(lines, fmt.Sprintf("Total sisa %d tagihan di atas: %s", len(lines), formatIDR(totalRemaining)))
			return strings.Join(lines, "\n")
		},
	}
}

// getInvoiceTool reads one invoice with tenant, period, line items,
// derived payment status + remaining — the verification step before
// recording any payment. Derived status mirrors the HTTP CASE
// expression (invoices feature): void / paid / partial / unpaid.
func getInvoiceTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "get_invoice",
		Description: "Detail satu tagihan berdasarkan ID: penghuni, kamar, periode, jatuh tempo, " +
			"total, terbayar, sisa, status pembayaran (lunas/sebagian/belum bayar/void), dan rincian item. " +
			"Wajib dipanggil sebelum mencatat pembayaran untuk memverifikasi sisa dan penghuni.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"invoice_id":{"type":"string","description":"UUID tagihan"}},"required":["invoice_id"]}`),
		Roles:      map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				InvoiceID string `json:"invoice_id"`
			}
			if err := json.Unmarshal(args, &p); err != nil || !validUUIDStr(p.InvoiceID) {
				return "error: invoice_id (UUID) wajib"
			}
			var out string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var name, label, periodStart, periodEnd, due, statusID, payStatus string
				var total, paid int64
				err := tx.QueryRow(ctx, `
					SELECT u.full_name, i.room_label, i.period_start::text, i.period_end::text,
					       i.due_date::text, i.total_idr, i.paid_idr, i.status,
					       CASE WHEN i.status = 'void' THEN 'void'
					            WHEN i.paid_idr >= i.total_idr THEN 'lunas'
					            WHEN i.paid_idr > 0 THEN 'sebagian'
					            ELSE 'belum bayar' END
					  FROM dblessing_invoices i
					  JOIN dblessing_users u ON u.id = i.user_id AND u.tenant_id = i.tenant_id
					 WHERE i.id = $1::uuid AND i.tenant_id = $2`, p.InvoiceID, tenantID).
					Scan(&name, &label, &periodStart, &periodEnd, &due, &total, &paid, &statusID, &payStatus)
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return errStr("tagihan tidak ditemukan")
					}
					return err
				}
				out = fmt.Sprintf("%s · %s · periode %s s.d. %s · jatuh tempo %s · total %s · terbayar %s · sisa %s · status %s",
					name, label, periodStart, periodEnd, due, formatIDR(total), formatIDR(paid), formatIDR(total-paid), payStatus)
				rows, err := tx.Query(ctx, `
					SELECT label, amount_idr FROM dblessing_invoice_items
					 WHERE tenant_id = $1 AND invoice_id = $2::uuid ORDER BY id`,
					tenantID, p.InvoiceID)
				if err != nil {
					return err
				}
				defer rows.Close()
				var items []string
				for rows.Next() {
					var itemLabel string
					var amt int64
					if err := rows.Scan(&itemLabel, &amt); err != nil {
						return err
					}
					items = append(items, fmt.Sprintf("%s %s", itemLabel, formatIDR(amt)))
				}
				if err := rows.Err(); err != nil {
					return err
				}
				if len(items) > 0 {
					out += " · rincian: " + strings.Join(items, "; ")
				}
				return nil
			})
			if err != nil {
				if msg := errStrMsg(err); msg != "" {
					return "error: " + msg
				}
				slog.Error("get_invoice failed", "tenant", tenantID, "err", err)
				return "error: gagal membaca tagihan"
			}
			return out
		},
	}
}
