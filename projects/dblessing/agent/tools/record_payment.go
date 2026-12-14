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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("dblessing", "record_rent_payment", recordRentPaymentTool) }

var validPayMethods = map[string]bool{"cash": true, "qris": true, "transfer": true, "other": true}

// recordRentPaymentTool records a CONFIRMED rent payment (staff
// tier only). Server-side guards mirror the HTTP staff-record
// endpoint: invoice locked, void check, remaining-balance check,
// idempotency dedupe, paid increment in the same TX, audit row.
// The skill file mandates: get_invoice first, confirm with the
// user, then call with a fresh idempotency key per instruction.
func recordRentPaymentTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "record_rent_payment",
		Description: "Mencatat pembayaran sewa TERKONFIRMASI untuk satu tagihan (tunai/QRIS/transfer yang sudah diterima). " +
			"Mutasi uang: wajib verifikasi sisa via get_invoice dan konfirmasi pengguna dulu. " +
			"amount_idr tidak boleh melebihi sisa tagihan. Sertakan idempotency_key unik per instruksi.",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"invoice_id":{"type":"string","description":"UUID tagihan"},
			"amount_idr":{"type":"integer","minimum":1,"description":"Nominal rupiah"},
			"method":{"type":"string","enum":["cash","qris","transfer","other"]},
			"idempotency_key":{"type":"string","description":"Kunci unik per instruksi pembayaran (cth: deskripsi transfer)"}
		},"required":["invoice_id","amount_idr"]}`),
		Mutating: true,
		Roles:    map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				InvoiceID      string `json:"invoice_id"`
				AmountIDR      int64  `json:"amount_idr"`
				Method         string `json:"method"`
				IdempotencyKey string `json:"idempotency_key"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: invalid arguments"
			}
			if p.InvoiceID == "" || p.AmountIDR <= 0 {
				return "error: invoice_id and amount_idr > 0 required"
			}
			method := strings.TrimSpace(p.Method)
			if method == "" {
				method = "other"
			}
			if !validPayMethods[method] {
				return "error: invalid method"
			}
			key := strings.TrimSpace(p.IdempotencyKey)

			var result string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var total, paid int64
				var status string
				if err := tx.QueryRow(ctx, `
					SELECT total_idr, paid_idr, status FROM dblessing_invoices
					 WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
					p.InvoiceID, tenantID).Scan(&total, &paid, &status); err != nil {
					return err
				}
				if status == "void" {
					return errStr("invoice is void")
				}
				// Dedupe BEFORE the remaining-balance guard: retrying
				// a successful full payment must report the original
				// record, not "exceeds remaining Rp0".
				if key != "" {
					var existingID string
					var existingAmount int64
					err := tx.QueryRow(ctx, `
						SELECT id::text, amount_idr FROM dblessing_payments
						 WHERE tenant_id = $1 AND idempotency_key = $2 LIMIT 1`,
						tenantID, key).Scan(&existingID, &existingAmount)
					if err == nil {
						result = fmt.Sprintf("sudah tercatat (idempotency): payment %s sebesar Rp%d sudah ada dengan kunci ini", existingID, existingAmount)
						return nil
					} else if err != pgx.ErrNoRows {
						return err
					}
				}
				if p.AmountIDR > total-paid {
					return errStr(fmt.Sprintf("amount exceeds remaining balance Rp%d", total-paid))
				}
				var keyAny any
				if key != "" {
					keyAny = key
				}
				now := timeNowUTC()
				var payID string
				if err := tx.QueryRow(ctx, `
					INSERT INTO dblessing_payments
					  (tenant_id, invoice_id, amount_idr, method, status, recorded_by, confirmed_by, confirmed_at, idempotency_key)
					VALUES ($1,$2::uuid,$3,$4,'confirmed','agent:record_rent_payment','agent:record_rent_payment',$5,$6)
					RETURNING id::text`,
					tenantID, p.InvoiceID, p.AmountIDR, method, now, keyAny).Scan(&payID); err != nil {
					var pgErr *pgconn.PgError
					if errorsAs23505(pgErr, err) && key != "" {
						result = "sudah tercatat (idempotency): pembayaran dengan kunci ini sudah ada"
						return nil
					}
					return err
				}
				if _, err := tx.Exec(ctx, `
					UPDATE dblessing_invoices SET paid_idr = paid_idr + $3, updated_at = now()
					 WHERE id = $1::uuid AND tenant_id = $2`,
					p.InvoiceID, tenantID, p.AmountIDR); err != nil {
					return err
				}
				if err := writeAgentAudit(ctx, tx, tenantID, "payment.record_agent", "payment", payID,
					map[string]any{"invoice_id": p.InvoiceID, "amount_idr": p.AmountIDR, "method": method}); err != nil {
					return err
				}
				result = fmt.Sprintf("pembayaran Rp%d tercatat (payment %s). Sisa tagihan sekarang Rp%d", p.AmountIDR, payID, total-paid-p.AmountIDR)
				return nil
			})
			if err != nil {
				if msg := errStrMsg(err); msg != "" {
					return "error: " + msg
				}
				slog.Error("record_rent_payment failed", "tenant", tenantID, "err", err)
				return "error: gagal mencatat pembayaran"
			}
			return result
		},
	}
}

type strErr string

func (e strErr) Error() string { return string(e) }
func errStr(s string) error    { return strErr(s) }
func errStrMsg(err error) string {
	if se, ok := errorsAsStrErr(err); ok {
		return string(se)
	}
	return ""
}
