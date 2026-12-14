package dblessingkost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("dblessing", "get_invoice_pdf_link", getInvoicePdfLinkTool) }

// getInvoicePdfLinkTool returns the same-origin download path for a
// tagihan's PDF document. The PDF itself is session-authorized
// (staff any / penyewa own, enforced by the backend endpoint);
// the tool only verifies the invoice exists in this tenant and
// hands back the path for the staff member's browser.
func getInvoicePdfLinkTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name:        "get_invoice_pdf_link",
		Description: "Mendapatkan tautan unduhan PDF tagihan (dokumen TAGIHAN) untuk satu invoice_id. Berikan tautan ini kepada pengguna sebagai unduhan; jangan tampilkan UUID mentah selain di dalam tautan.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"invoice_id":{"type":"string","description":"UUID tagihan"}},"required":["invoice_id"]}`),
		Roles:       map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				InvoiceID string `json:"invoice_id"`
			}
			if err := json.Unmarshal(args, &p); err != nil || !validUUIDStr(p.InvoiceID) {
				return "error: invoice_id (UUID) wajib"
			}
			var found bool
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `
					SELECT EXISTS(SELECT 1 FROM dblessing_invoices
					 WHERE id = $1::uuid AND tenant_id = $2)`,
					p.InvoiceID, tenantID).Scan(&found)
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return "error: tagihan tidak ditemukan"
				}
				slog.Error("get_invoice_pdf_link failed", "tenant", tenantID, "err", err)
				return "error: gagal memeriksa tagihan"
			}
			if !found {
				return "error: tagihan tidak ditemukan"
			}
			return fmt.Sprintf("PDF tagihan dapat diunduh dari tautan portal: /api/invoices/%s/pdf — sampaikan sebagai tautan unduhan kepada pengguna (dokumen hanya terbuka untuk akun yang berhak atas tagihan ini).", p.InvoiceID)
		},
	}
}
