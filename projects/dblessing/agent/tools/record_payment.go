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
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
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
			"method":{"type":"string","enum":["cash","qris","transfer","other"],"description":"Metode: cash=tunai, qris, transfer, other"},
			"idempotency_key":{"type":"string","maxLength":128,"description":"Kunci unik per instruksi pembayaran; dipakai ulang persis hanya saat retry instruksi yang sama"},
			"reference":{"type":"string","maxLength":500,"description":"Referensi transfer interior (opsional)"},
			"note":{"type":"string","maxLength":2000,"description":"Catatan (opsional)"}
		},"required":["invoice_id","amount_idr","method","idempotency_key"]}`),
		Mutating: true,
		Roles:    map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				InvoiceID      string `json:"invoice_id"`
				AmountIDR      int64  `json:"amount_idr"`
				Method         string `json:"method"`
				IdempotencyKey string `json:"idempotency_key"`
				Reference      string `json:"reference"`
				Note           string `json:"note"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: argumen tidak valid"
			}
			if !validUUIDStr(p.InvoiceID) || p.AmountIDR <= 0 {
				return "error: invoice_id (UUID) dan amount_idr > 0 wajib"
			}
			method := strings.TrimSpace(p.Method)
			if !validPayMethods[method] {
				return "error: method wajib salah satu cash/qris/transfer/other (cash = tunai)"
			}
			key := strings.TrimSpace(p.IdempotencyKey)
			if key == "" || len(key) > 128 {
				return "error: idempotency_key wajib (maks 128 karakter) — kunci yang sama dipakai hanya untuk retry instruksi yang sama"
			}
			if len(p.Reference) > 500 || len(p.Note) > 2000 {
				return "error: reference maks 500 / note maks 2000 karakter"
			}

			var result string
			var notifyUID, notifyTag string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var total, paid int64
				var status, invUser string
				if err := tx.QueryRow(ctx, `
					SELECT total_idr, paid_idr, status, user_id::text FROM dblessing_invoices
					 WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
					p.InvoiceID, tenantID).Scan(&total, &paid, &status, &invUser); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return errStr("tagihan tidak ditemukan")
					}
					return err
				}
				if status == "void" {
					return errStr("tagihan sudah dibatalkan (void)")
				}
				// Dedupe BEFORE the remaining-balance guard: retrying
				// a successful full payment must report the original
				// record, not "exceeds remaining Rp0". A key hit only
				// counts as the same payment when invoice, amount AND
				// confirmed status all match — anything else is a key
				// reuse and must fail loudly, never fake success.
				{
					var existingID, existingInvoice, existingStatus string
					var existingAmount int64
					err := tx.QueryRow(ctx, `
						SELECT id::text, invoice_id::text, amount_idr, status FROM dblessing_payments
						 WHERE tenant_id = $1 AND idempotency_key = $2 LIMIT 1`,
						tenantID, key).Scan(&existingID, &existingInvoice, &existingAmount, &existingStatus)
					if err == nil {
						if existingInvoice != p.InvoiceID || existingAmount != p.AmountIDR || existingStatus != "confirmed" {
							return errStr("kunci idempotency sudah dipakai pembayaran lain (tagihan/nominal/status berbeda) — catat dengan kunci baru")
						}
						result = fmt.Sprintf("sudah tercatat (idempotency): pembayaran %s sebesar %s sudah ada", existingID, formatIDR(existingAmount))
						return nil
					} else if err != pgx.ErrNoRows {
						return err
					}
				}
				if p.AmountIDR > total-paid {
					return errStr(fmt.Sprintf("melebihi sisa tagihan %s — catat sebesar sisa, atau batal?", formatIDR(total-paid)))
				}
				now := timeNowUTC()
				var payID string
				if err := tx.QueryRow(ctx, `
					INSERT INTO dblessing_payments
					  (tenant_id, invoice_id, amount_idr, method, status, recorded_by, confirmed_by, confirmed_at, idempotency_key, reference, note, paid_after_idr)
					VALUES ($1,$2::uuid,$3,$4,'confirmed','agent:record_rent_payment','agent:record_rent_payment',$5,$6,$7,$8,$9)
					RETURNING id::text`,
					tenantID, p.InvoiceID, p.AmountIDR, method, now, key, strings.TrimSpace(p.Reference), strings.TrimSpace(p.Note), paid+p.AmountIDR).Scan(&payID); err != nil {
					var pgErr *pgconn.PgError
					if errorsAs23505(pgErr, err) {
						return errStr("kunci idempotency sudah dipakai pembayaran lain — catat dengan kunci baru")
					}
					return err
				}
				if _, err := tx.Exec(ctx, `
					UPDATE dblessing_invoices SET paid_idr = paid_idr + $3, updated_at = now()
					 WHERE id = $1::uuid AND tenant_id = $2`,
					p.InvoiceID, tenantID, p.AmountIDR); err != nil {
					return err
				}
				notifyUID = invUser
				notifyTag = "payment:" + payID + ":recorded"
				notifyBody := fmt.Sprintf("Pembayaran %s untuk tagihan ini telah dikonfirmasi. Terima kasih!", formatIDR(p.AmountIDR))
				if err := dblshared.InsertNotification(ctx, tx, tenantID, notifyUID, "payment",
					"Pembayaran tercatat", notifyBody, "/penghuni/pembayaran", notifyTag); err != nil {
					return err
				}
				if err := writeAgentAudit(ctx, tx, tenantID, "payment.record_agent", "payment", payID,
					map[string]any{"invoice_id": p.InvoiceID, "amount_idr": p.AmountIDR, "method": method}); err != nil {
					return err
				}
				result = fmt.Sprintf("pembayaran %s via %s tercatat (payment %s). Sisa tagihan sekarang %s", formatIDR(p.AmountIDR), methodLabelID(method), payID, formatIDR(total-paid-p.AmountIDR))
				return nil
			})
			if err != nil {
				if msg := errStrMsg(err); msg != "" {
					return "error: " + msg
				}
				slog.Error("record_rent_payment failed", "tenant", tenantID, "err", err)
				return "error: gagal mencatat pembayaran"
			}
			if err == nil && notifyUID != "" {
				dblshared.DispatchPush(ctx, pool, tenantID, []dblshared.PushJob{{
					UserID: notifyUID, Title: "Pembayaran tercatat",
					Body: "Pembayaran Anda telah dikonfirmasi. Buka portal untuk detail.",
					URL:  "/penghuni/pembayaran", Tag: notifyTag,
				}})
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
