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

func init() { agentstools.Register("centrum", "list_blocks", listBlocksTool) }

// list_blocks shows court blocks (maintenance/private events) so the
// model can answer "why is Lapangan 1 blocked tomorrow?" and find the
// block_id for unblock_court.
func listBlocksTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "list_blocks",
		Description: "Court blocks on a date (defaults to today): facility, hours and " +
			"reason. A null facility means all courts are blocked.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"date":{"type":"string","format":"date","description":"defaults to today (WIB)"},"facility_id":{"type":"string","description":"optional facility id filter"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Date       string `json:"date"`
				FacilityID string `json:"facility_id"`
			}
			_ = json.Unmarshal(args, &p)
			date := strings.TrimSpace(p.Date)
			if date == "" {
				date = agentstools.WibNow().Format("2006-01-02")
			}
			var rows []string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				sql := `SELECT b.id::text, COALESCE(f.name, 'Semua lapangan'),
				               b.start_time::text, b.end_time::text, b.reason
						  FROM sports_court_blocks b
						  LEFT JOIN sports_facilities f ON f.id = b.facility_id AND f.tenant_id = b.tenant_id
						 WHERE b.tenant_id=$1 AND b.block_date=$2::date`
				qargs := []any{tenantID, date}
				if p.FacilityID != "" {
					qargs = append(qargs, p.FacilityID)
					sql += fmt.Sprintf(" AND b.facility_id=$%d::uuid", len(qargs))
				}
				sql += " ORDER BY b.start_time LIMIT 50"
				r, err := tx.Query(ctx, sql, qargs...)
				if err != nil {
					return err
				}
				defer r.Close()
				for r.Next() {
					var id, facility, start, end, reason string
					if err := r.Scan(&id, &facility, &start, &end, &reason); err != nil {
						return err
					}
					rows = append(rows, fmt.Sprintf("%s %s-%s · %s · %s (id %s)",
						facility, start[:5], end[:5], reason, date, id))
				}
				return r.Err()
			})
			if err != nil {
				return "error: " + err.Error()
			}
			if len(rows) == 0 {
				return fmt.Sprintf("no court blocks on %s", date)
			}
			return strings.Join(rows, "\n")
		},
	}
}
