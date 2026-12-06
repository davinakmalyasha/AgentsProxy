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

func init() { agentstools.Register("centrum", "list_booking_payments", listBookingPaymentsTool) }

// list_booking_payments is the owner-side ledger read: payments for one
// booking, or across a paid_at window. Tombstoned payments
// (deleted_at set by delete_payment) are hidden, matching the API.
func listBookingPaymentsTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "list_booking_payments",
		Description: "Booking payments ledger (owner only): filter by booking_id " +
			"and/or paid_at window [from, to). Returns payment ids for " +
			"delete_payment. Soft-deleted payments are excluded.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"booking_id":{"type":"string"},"from":{"type":"string","format":"date","description":"paid on or after"},"to":{"type":"string","format":"date","description":"paid before (exclusive)"},"limit":{"type":"integer","description":"default 25, max 100"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				BookingID string `json:"booking_id"`
				From      string `json:"from"`
				To        string `json:"to"`
				Limit     int    `json:"limit"`
			}
			_ = json.Unmarshal(args, &p)
			limit := p.Limit
			if limit <= 0 {
				limit = 25
			}
			if limit > 100 {
				limit = 100
			}
			var rows []string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				sql := `SELECT p.id::text, p.booking_id::text, b.customer_name, b.date::text,
				               p.amount, p.method, p.paid_at::text, COALESCE(p.note,'')
						  FROM sports_payments p
						  JOIN sports_bookings b ON b.id = p.booking_id AND b.tenant_id = p.tenant_id
						 WHERE p.tenant_id=$1 AND p.deleted_at IS NULL`
				qargs := []any{tenantID}
				if strings.TrimSpace(p.BookingID) != "" {
					qargs = append(qargs, strings.TrimSpace(p.BookingID))
					sql += fmt.Sprintf(" AND p.booking_id=$%d::uuid", len(qargs))
				}
				if strings.TrimSpace(p.From) != "" {
					qargs = append(qargs, strings.TrimSpace(p.From))
					sql += fmt.Sprintf(" AND p.paid_at >= $%d::date", len(qargs))
				}
				if strings.TrimSpace(p.To) != "" {
					qargs = append(qargs, strings.TrimSpace(p.To))
					sql += fmt.Sprintf(" AND p.paid_at < $%d::date", len(qargs))
				}
				qargs = append(qargs, limit)
				sql += fmt.Sprintf(" ORDER BY p.paid_at DESC LIMIT $%d", len(qargs))
				r, err := tx.Query(ctx, sql, qargs...)
				if err != nil {
					return err
				}
				defer r.Close()
				for r.Next() {
					var id, bookingID, customer, date, method, paidAt, note string
					var amount float64
					if err := r.Scan(&id, &bookingID, &customer, &date, &amount, &method, &paidAt, &note); err != nil {
						return err
					}
					line := fmt.Sprintf("%s · %s · %s (%s) · %s %s (payment id %s)",
						date, customer, agentstools.Idr(amount), method, paidAt[:10], bookingID[:8], id)
					if strings.TrimSpace(note) != "" {
						line += " · note: " + note
					}
					rows = append(rows, line)
				}
				return r.Err()
			})
			if err != nil {
				return "error: " + err.Error()
			}
			if len(rows) == 0 {
				return "no payments match"
			}
			return strings.Join(rows, "\n")
		},
	}
}
