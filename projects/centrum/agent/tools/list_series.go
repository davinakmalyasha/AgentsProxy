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

func init() { agentstools.Register("centrum", "list_series", listSeriesTool) }

// list_series is the read side of weekly subscriptions — find the
// series_id (and current status) before manage_series acts on it.
func listSeriesTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "list_series",
		Description: "Recurring weekly booking series (subscriptions): customer, court, " +
			"weekday, hours, status. Optional status filter: active|paused|ended.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"status":{"type":"string","description":"active|paused|ended, omit for all"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(args, &p)
			var rows []string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				sql := `SELECT s.id::text, s.customer_name, f.name, s.weekday,
				               s.start_time::text, s.end_time::text, s.status,
				               s.start_date::text, COALESCE(s.end_date::text, '')
						  FROM sports_recurring_series s
						  LEFT JOIN sports_facilities f ON f.id = s.facility_id AND f.tenant_id = s.tenant_id
						 WHERE s.tenant_id=$1 AND s.deleted_at IS NULL`
				qargs := []any{tenantID}
				if p.Status != "" {
					qargs = append(qargs, strings.TrimSpace(p.Status))
					sql += fmt.Sprintf(" AND s.status=$%d", len(qargs))
				}
				sql += " ORDER BY s.customer_name LIMIT 50"
				r, err := tx.Query(ctx, sql, qargs...)
				if err != nil {
					return err
				}
				defer r.Close()
				weekdays := []string{"Minggu", "Senin", "Selasa", "Rabu", "Kamis", "Jumat", "Sabtu"}
				for r.Next() {
					var id, customer, facility, start, end, status, startDate, endDate string
					var weekday int
					if err := r.Scan(&id, &customer, &facility, &weekday, &start, &end, &status, &startDate, &endDate); err != nil {
						return err
					}
					wd := "?"
					if weekday >= 0 && weekday < len(weekdays) {
						wd = weekdays[weekday]
					}
					until := ""
					if endDate != "" {
						until = " until " + endDate
					}
					rows = append(rows, fmt.Sprintf("%s · %s %s-%s · %s · %s (from %s%s) (id %s)",
						customer, wd, start[:5], end[:5], facility, status, startDate, until, id))
				}
				return r.Err()
			})
			if err != nil {
				return "error: " + err.Error()
			}
			if len(rows) == 0 {
				return "no recurring series found"
			}
			return strings.Join(rows, "\n")
		},
	}
}
