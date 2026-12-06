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

func init() { agentstools.Register("centrum", "set_booking_status", setBookingStatusTool) }

// validBookingTransitions mirrors the bookings feature's state machine
// (minus cancelled, which goes through cancel_booking so the paid-note
// rule stays in exactly one place).
var validBookingTransitions = map[string][]string{
	"pending":    {"confirmed"},
	"confirmed":  {"checked_in", "no_show"},
	"checked_in": {"completed", "no_show"},
}

// set_booking_status moves a booking along the same state machine the
// Jadwal PATCH endpoint enforces — validated inside the transaction and
// written with a compare-and-set on the current status, so a concurrent
// staff action turns into a clear conflict instead of a silent overwrite.
// Moving to no_show bumps the linked customer's no-show count, as the
// HTTP path does.
func setBookingStatusTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "set_booking_status", Mutating: true,
		Description: "Change a booking's status: confirm (pending→confirmed), check in " +
			"a guest who arrived (confirmed→checked_in), complete a finished " +
			"session (checked_in→completed), or mark no-show. To cancel, use " +
			"cancel_booking instead. Find the id with find_bookings first.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"booking_id":{"type":"string","description":"the booking id"},"status":{"type":"string","description":"confirmed|checked_in|completed|no_show"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				BookingID string `json:"booking_id"`
				Status    string `json:"status"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.BookingID) == "" {
				return "error: booking_id and status required"
			}
			target := strings.TrimSpace(p.Status)
			switch target {
			case "confirmed", "checked_in", "completed", "no_show":
			default:
				return "error: status must be confirmed, checked_in, completed or no_show (use cancel_booking to cancel)"
			}
			var affected int64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var current string
				if err := tx.QueryRow(ctx,
					`SELECT status FROM sports_bookings WHERE id=$1::uuid AND tenant_id=$2 FOR UPDATE`,
					p.BookingID, tenantID).Scan(&current); err != nil {
					return err
				}
				allowed := false
				for _, a := range validBookingTransitions[current] {
					if a == target {
						allowed = true
					}
				}
				if !allowed {
					return fmt.Errorf("cannot change status from %s to %s", current, target)
				}
				tag, err := tx.Exec(ctx,
					`UPDATE sports_bookings SET status=$1, updated_at=now()
					  WHERE id=$2::uuid AND tenant_id=$3 AND status=$4`,
					target, p.BookingID, tenantID, current)
				if err != nil {
					return err
				}
				affected = tag.RowsAffected()
				if affected > 0 && target == "no_show" {
					if _, err := tx.Exec(ctx,
						`UPDATE sports_customers SET no_show_count = no_show_count + 1
						  WHERE tenant_id=$1 AND deleted_at IS NULL AND (
						    id = (SELECT customer_id FROM sports_bookings WHERE id=$2::uuid AND customer_id IS NOT NULL)
						    OR phone = (SELECT customer_phone FROM sports_bookings WHERE id=$2::uuid)
						  )`,
						tenantID, p.BookingID); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return "error: booking not found"
				}
				return "error: " + err.Error()
			}
			if affected == 0 {
				return "error: status already changed by someone else"
			}
			return fmt.Sprintf("booking %s is now %s", p.BookingID, target) +
				cardSuffix("booking", "Status booking diperbarui", target, "ID: "+p.BookingID)
		},
	}
}
