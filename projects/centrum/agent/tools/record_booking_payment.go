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
	"strings"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "record_booking_payment", recordBookingPaymentTool) }

// record_booking_payment mirrors the payments create endpoint exactly:
// one row-locked read, outstanding computed from price/override_price
// minus payments already taken, overpayment refused, idempotency dedup
// inside the write transaction. recorded_by stays NULL for agent calls
// (the chat carries no staff identity into tools); the payment_status
// trigger recomputes paid/partial/unpaid on insert as usual.
func recordBookingPaymentTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "record_booking_payment", Mutating: true,
		Description: "Record a customer payment for a booking (cash or QRIS, offline " +
			"money — the ledger entry only). Use when the user says a customer " +
			"paid. Find the booking_id with find_bookings first. Amounts above " +
			"the outstanding balance are refused by the tool itself.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"booking_id":{"type":"string","description":"the booking id, from find_bookings"},"amount":{"type":"number","description":"amount, must be more than 0"},"method":{"type":"string","description":"cash|qris, defaults to cash"},"note":{"type":"string","description":"optional note"},"idempotency_key":{"type":"string","description":"optional unique key per payment request; a repeated key returns the existing payment"}},"required":["booking_id","amount"]}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				BookingID      string  `json:"booking_id"`
				Amount         float64 `json:"amount"`
				Method         string  `json:"method"`
				Note           string  `json:"note"`
				IdempotencyKey string  `json:"idempotency_key"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.BookingID) == "" {
				return "error: booking_id and amount required"
			}
			if p.Amount <= 0 {
				return "error: amount must be > 0"
			}
			method := strings.TrimSpace(p.Method)
			if method == "" {
				method = "cash"
			}
			if method != "cash" && method != "qris" {
				return "error: method must be cash or qris"
			}
			idem := strings.TrimSpace(p.IdempotencyKey)

			var id string
			var remaining float64
			var deduplicated bool
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				if idem != "" {
					qerr := tx.QueryRow(ctx,
						`SELECT id::text FROM sports_payments WHERE tenant_id=$1 AND idempotency_key=$2`,
						tenantID, idem).Scan(&id)
					if qerr == nil {
						deduplicated = true
						return nil
					}
					if !errors.Is(qerr, pgx.ErrNoRows) {
						return qerr
					}
				}
				var price, overridePrice *float64
				var paid float64
				if err := tx.QueryRow(ctx,
					`SELECT b.price, b.override_price,
					        (SELECT COALESCE(SUM(p.amount),0) FROM sports_payments p WHERE p.booking_id=$1::uuid AND p.tenant_id=$2 AND p.deleted_at IS NULL)
					   FROM sports_bookings b WHERE b.id=$1::uuid AND b.tenant_id=$2 FOR UPDATE`,
					p.BookingID, tenantID).Scan(&price, &overridePrice, &paid); err != nil {
					return err
				}
				effective := 0.0
				if overridePrice != nil {
					effective = *overridePrice
				} else if price != nil {
					effective = *price
				}
				outstanding := effective - paid
				if outstanding <= 0 {
					return errors.New("booking already paid")
				}
				if p.Amount > outstanding {
					return fmt.Errorf("amount %s exceeds outstanding %s", agentstools.Idr(p.Amount), agentstools.Idr(outstanding))
				}
				remaining = outstanding - p.Amount
				return tx.QueryRow(ctx,
					`INSERT INTO sports_payments (tenant_id, booking_id, amount, method, note, recorded_by, idempotency_key)
					 VALUES ($1,$2::uuid,$3,$4,$5,NULL,NULLIF($6,'')) RETURNING id::text`,
					tenantID, p.BookingID, p.Amount, method, p.Note, idem).Scan(&id)
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return "error: booking not found"
				}
				return "error: " + err.Error()
			}
			if deduplicated {
				return fmt.Sprintf("payment already recorded (id %s)", id)
			}
			return fmt.Sprintf("recorded %s payment of %s for booking %s; remaining %s (payment id %s)",
				method, agentstools.Idr(p.Amount), p.BookingID, agentstools.Idr(remaining), id) +
				cardSuffix("payment", "Pembayaran tercatat", method,
					fmt.Sprintf("%s · sisa %s", agentstools.Idr(p.Amount), agentstools.Idr(remaining)))
		},
	}
}
