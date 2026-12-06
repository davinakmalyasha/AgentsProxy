// Package centrumbadminton implements Centrum Badminton's agent tools.
//
// One file per tool. Each file is self-contained: the Args shape, the
// description the model sees, and the Run function that executes it.
package centrumbadminton

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "update_payment", updatePaymentTool) }

// update_payment mirrors the payments PATCH endpoint (owner-only):
// edit amount/method/note on one ledger row. An amount edit re-checks
// the outstanding balance under row locks exactly as the handler does,
// so the ledger can never say more was collected than the booking is
// worth. Find the payment_id with list_booking_payments first.
func updatePaymentTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "update_payment", Mutating: true,
		Description: "Edit a booking payment: amount, method (cash/qris), or note. " +
			"Owner only. Find the payment_id with list_booking_payments first. " +
			"An amount above the booking's outstanding balance is refused. " +
			"To remove a payment entirely use delete_payment instead.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"payment_id":{"type":"string"},"amount":{"type":"number","description":"must be more than 0"},"method":{"type":"string","description":"cash|qris"},"note":{"type":"string"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				PaymentID string   `json:"payment_id"`
				Amount    *float64 `json:"amount"`
				Method    *string  `json:"method"`
				Note      *string  `json:"note"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.PaymentID) == "" {
				return "error: payment_id required (find it with list_booking_payments)"
			}
			if p.Amount != nil && *p.Amount <= 0 {
				return "error: amount must be > 0"
			}
			if p.Method != nil && *p.Method != "cash" && *p.Method != "qris" {
				return "error: method must be cash or qris"
			}
			sets := []string{}
			txargs := []any{}
			idx := 1
			add := func(col string, v any) {
				sets = append(sets, col+" = $"+strconv.Itoa(idx))
				txargs = append(txargs, v)
				idx++
			}
			if p.Amount != nil {
				add("amount", *p.Amount)
			}
			if p.Method != nil {
				add("method", *p.Method)
			}
			if p.Note != nil {
				add("note", *p.Note)
			}
			if len(sets) == 0 {
				return "error: no fields to update"
			}
			paymentID := strings.TrimSpace(p.PaymentID)
			txargs = append(txargs, paymentID, tenantID)
			sql := fmt.Sprintf("UPDATE sports_payments SET %s WHERE id=$%d::uuid AND tenant_id=$%d AND deleted_at IS NULL",
				strings.Join(sets, ", "), idx, idx+1)
			var affected int64
			var overpayErr error
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				if p.Amount != nil {
					var bookingID string
					if err := tx.QueryRow(ctx,
						`SELECT booking_id::text FROM sports_payments
						  WHERE id=$1::uuid AND tenant_id=$2 AND deleted_at IS NULL FOR UPDATE`,
						paymentID, tenantID).Scan(&bookingID); err != nil {
						return err
					}
					var price, overridePrice *float64
					if err := tx.QueryRow(ctx,
						`SELECT price, override_price FROM sports_bookings
						  WHERE id=$1::uuid AND tenant_id=$2 FOR UPDATE`,
						bookingID, tenantID).Scan(&price, &overridePrice); err != nil {
						return err
					}
					effective := 0.0
					if overridePrice != nil {
						effective = *overridePrice
					} else if price != nil {
						effective = *price
					}
					var paid float64
					if err := tx.QueryRow(ctx,
						`SELECT COALESCE(SUM(amount),0) FROM sports_payments
						  WHERE booking_id=$1::uuid AND tenant_id=$2 AND id<>$3::uuid AND deleted_at IS NULL`,
						bookingID, tenantID, paymentID).Scan(&paid); err != nil {
						return err
					}
					if newTotal := paid + *p.Amount; newTotal > effective+1e-9 {
						overpayErr = fmt.Errorf("amount %s exceeds outstanding %s",
							agentstools.Idr(*p.Amount), agentstools.Idr(effective-paid))
						return overpayErr
					}
				}
				tag, err := tx.Exec(ctx, sql, txargs...)
				if err != nil {
					return err
				}
				affected = tag.RowsAffected()
				return nil
			})
			if overpayErr != nil {
				return "error: " + overpayErr.Error()
			}
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return "error: payment not found"
				}
				return "error: " + err.Error()
			}
			if affected == 0 {
				return "error: payment not found"
			}
			return fmt.Sprintf("payment updated (id %s)", paymentID) +
				cardSuffix("payment", "Pembayaran diperbarui", "", "ID: "+paymentID)
		},
	}
}
