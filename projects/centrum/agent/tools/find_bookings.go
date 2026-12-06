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

func init() { agentstools.Register("centrum", "find_bookings", findBookingsTool) }

// find_bookings is the cross-date lookup list_bookings cannot do: find a
// customer's bookings by name/phone anywhere in time, which is how the
// model obtains a booking_id for cancel/reschedule/payment actions
// without guessing.
func findBookingsTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "find_bookings",
		Description: "Search bookings by customer name or phone (partial), optionally " +
			"within a date range and/or status. Use to find a booking_id before " +
			"cancel/reschedule/payment actions.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"customer_name":{"type":"string","description":"customer name fragment"},"phone":{"type":"string","description":"phone fragment"},"from":{"type":"string","format":"date","description":"first date, inclusive"},"to":{"type":"string","format":"date","description":"last date, inclusive"},"status":{"type":"string","description":"pending|confirmed|checked_in|completed|cancelled|no_show"},"limit":{"type":"integer","description":"max rows, default 10, max 50"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				CustomerName string `json:"customer_name"`
				Phone        string `json:"phone"`
				From         string `json:"from"`
				To           string `json:"to"`
				Status       string `json:"status"`
				Limit        int    `json:"limit"`
			}
			_ = json.Unmarshal(args, &p)
			if strings.TrimSpace(p.CustomerName) == "" && strings.TrimSpace(p.Phone) == "" && p.From == "" && p.To == "" {
				return "error: give customer_name, phone, or a date range"
			}
			limit := p.Limit
			if limit <= 0 {
				limit = 10
			}
			if limit > 50 {
				limit = 50
			}
			var rows []string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				sql := `SELECT b.id::text, b.date::text, b.start_time::text, b.end_time::text,
				               f.name, b.customer_name, b.customer_phone, b.status, b.payment_status, b.price
						  FROM sports_bookings b
						  LEFT JOIN sports_facilities f ON f.id = b.facility_id AND f.tenant_id = b.tenant_id
						 WHERE b.tenant_id=$1`
				qargs := []any{tenantID}
				add := func(cond string, v any, cast string) {
					qargs = append(qargs, v)
					sql += fmt.Sprintf(" AND %s $%d%s", cond, len(qargs), cast)
				}
				if p.CustomerName != "" {
					add("b.customer_name ILIKE", "%"+p.CustomerName+"%", "")
				}
				if core := phoneCore(p.Phone); core != "" {
					qargs = append(qargs, core)
					sql += fmt.Sprintf(" AND "+phoneDigitsSQL, "b.customer_phone", fmt.Sprintf("$%d", len(qargs)))
				}
				if p.From != "" {
					add("b.date >=", p.From, "::date")
				}
				if p.To != "" {
					add("b.date <=", p.To, "::date")
				}
				if p.Status != "" {
					add("b.status =", strings.TrimSpace(p.Status), "")
				}
				qargs = append(qargs, limit)
				sql += fmt.Sprintf(" ORDER BY b.date DESC, b.start_time DESC LIMIT $%d", len(qargs))
				r, err := tx.Query(ctx, sql, qargs...)
				if err != nil {
					return err
				}
				defer r.Close()
				for r.Next() {
					var id, date, start, end, facility, customer, phone, status, payStatus string
					var price float64
					if err := r.Scan(&id, &date, &start, &end, &facility, &customer, &phone, &status, &payStatus, &price); err != nil {
						return err
					}
					rows = append(rows, fmt.Sprintf("%s %s-%s %s · %s (%s) · %s/%s · %s (id %s)",
						date, start[:5], end[:5], facility, customer, phone, status, payStatus, agentstools.Idr(price), id))
				}
				return r.Err()
			})
			if err != nil {
				return "error: " + err.Error()
			}
			if len(rows) == 0 {
				return "no bookings match"
			}
			return strings.Join(rows, "\n")
		},
	}
}
