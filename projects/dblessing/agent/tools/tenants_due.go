package dblessingkost

import (
	"context"
	"encoding/json"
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
// morning briefing source. Read-only; staff/client tiers.
func listTenantsDueTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "list_tenants_due",
		Description: "Daftar tagihan belum lunas (belum bayar/sebagian) terurut jatuh tempo terlama dulu, " +
			"dengan sisa tagihan. Gunakan untuk pertanyaan 'siapa yang belum bayar'.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":50,"description":"Maks baris (default 20)"}}}`),
		Roles:      map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Limit *int `json:"limit"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &p); err != nil {
					return "error: invalid arguments"
				}
			}
			limit := 20
			if p.Limit != nil {
				if *p.Limit < 1 || *p.Limit > 50 {
					return "error: limit must be 1..50"
				}
				limit = *p.Limit
			}
			var lines []string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				rows, err := tx.Query(ctx, `
					SELECT u.full_name, i.room_label, i.due_date::text, (i.total_idr - i.paid_idr), i.id::text
					  FROM dblessing_invoices i
					  JOIN dblessing_users u ON u.id = i.user_id AND u.tenant_id = i.tenant_id
					 WHERE i.tenant_id = $1 AND i.status = 'issued' AND i.paid_idr < i.total_idr
					 ORDER BY i.due_date ASC, i.id ASC LIMIT $2`, tenantID, limit)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var name, label, due, invID string
					var remaining int64
					if err := rows.Scan(&name, &label, &due, &remaining, &invID); err != nil {
						return err
					}
					lines = append(lines, fmt.Sprintf("%s · %s · jatuh tempo %s · sisa Rp%d · invoice %s", name, label, due, remaining, invID))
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
			return strings.Join(lines, "\n")
		},
	}
}

// getInvoiceTool reads one invoice with line items + remaining —
// the verification step before recording any payment.
func getInvoiceTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "get_invoice",
		Description: "Detail satu tagihan berdasarkan ID: label kamar, jatuh tempo, total, terbayar, sisa, status. " +
			"Wajib dipanggil sebelum mencatat pembayaran untuk memverifikasi sisa.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"invoice_id":{"type":"string","description":"UUID tagihan"}},"required":["invoice_id"]}`),
		Roles:      map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				InvoiceID string `json:"invoice_id"`
			}
			if err := json.Unmarshal(args, &p); err != nil || p.InvoiceID == "" {
				return "error: invoice_id required"
			}
			var out string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var label, due, status string
				var total, paid int64
				err := tx.QueryRow(ctx, `
					SELECT room_label, due_date::text, total_idr, paid_idr, status
					  FROM dblessing_invoices
					 WHERE id = $1::uuid AND tenant_id = $2`, p.InvoiceID, tenantID).
					Scan(&label, &due, &total, &paid, &status)
				if err != nil {
					return err
				}
				out = fmt.Sprintf("%s · jatuh tempo %s · total Rp%d · terbayar Rp%d · sisa Rp%d · status %s",
					label, due, total, paid, total-paid, status)
				return nil
			})
			if err != nil {
				slog.Error("get_invoice failed", "tenant", tenantID, "err", err)
				return "error: tagihan tidak ditemukan atau gagal membaca data"
			}
			return out
		},
	}
}
