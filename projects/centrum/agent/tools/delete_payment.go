// Package centrumbadminton implements Centrum Badminton's agent tools.
//
// One file per tool. Each file is self-contained: the Args shape, the
// description the model sees, and the Run function that executes it.
package centrumbadminton

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "delete_payment", deletePaymentTool) }

// delete_payment mirrors the payments DELETE endpoint: tombstone the
// ledger row (deleted_at + freed idempotency key) so the recalc trigger
// drops the booking's payment_status by itself. Owner only. Find the
// payment id with list_booking_payments first.
func deletePaymentTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "delete_payment", Mutating: true,
		Description: "Delete (tombstone) a booking payment by id — the booking's " +
			"paid status drops accordingly. Owner only. Use only for mistaken " +
			"entries; find the payment_id with list_booking_payments first.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"payment_id":{"type":"string","description":"the payment id, from list_booking_payments"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				PaymentID string `json:"payment_id"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.PaymentID) == "" {
				return "error: payment_id required (find it with list_booking_payments)"
			}
			var affected int64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				tag, err := tx.Exec(ctx,
					`UPDATE sports_payments SET deleted_at = now(), deleted_by = '', idempotency_key = NULL
					  WHERE id=$1::uuid AND tenant_id=$2 AND deleted_at IS NULL`,
					strings.TrimSpace(p.PaymentID), tenantID)
				if err != nil {
					return err
				}
				affected = tag.RowsAffected()
				return nil
			})
			if err != nil {
				return "error: " + err.Error()
			}
			if affected == 0 {
				return "error: payment not found (already deleted?)"
			}
			return fmt.Sprintf("payment deleted (id %s)", strings.TrimSpace(p.PaymentID)) +
				cardSuffix("payment", "Pembayaran dihapus", "", "ID: "+strings.TrimSpace(p.PaymentID))
		},
	}
}
