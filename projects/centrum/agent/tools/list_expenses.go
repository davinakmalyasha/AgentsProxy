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

func init() { agentstools.Register("centrum", "list_expenses", listExpensesTool) }

// list_expenses is the detail behind the expenses total the money tools
// report: what was spent, on what, and the period total. Owner only,
// like the Pengeluaran page and every money-range tool.
func listExpensesTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "list_expenses",
		Description: "Expenses in a period [from, to) with the total. Defaults to the " +
			"current month (WIB). Owner only.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"from":{"type":"string","format":"date","description":"start date, inclusive, defaults to this month"},"to":{"type":"string","format":"date","description":"end date, EXCLUSIVE, defaults to next month"},"category":{"type":"string","description":"optional category filter"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				From     string `json:"from"`
				To       string `json:"to"`
				Category string `json:"category"`
			}
			_ = json.Unmarshal(args, &p)
			now := agentstools.WibNow()
			from := strings.TrimSpace(p.From)
			if from == "" {
				from = now.Format("2006-01") + "-01"
			}
			to := strings.TrimSpace(p.To)
			if to == "" {
				to = now.AddDate(0, 1, 0).Format("2006-01") + "-01"
			}
			var rows []string
			var total float64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				sql := `SELECT spent_at::text, category, amount, note
						  FROM sports_expenses
						 WHERE tenant_id=$1 AND deleted_at IS NULL AND spent_at >= $2::date AND spent_at < $3::date`
				qargs := []any{tenantID, from, to}
				if p.Category != "" {
					qargs = append(qargs, strings.TrimSpace(p.Category))
					sql += fmt.Sprintf(" AND category=$%d", len(qargs))
				}
				sql += " ORDER BY spent_at DESC LIMIT 50"
				r, err := tx.Query(ctx, sql, qargs...)
				if err != nil {
					return err
				}
				defer r.Close()
				for r.Next() {
					var date, cat, note string
					var amount float64
					if err := r.Scan(&date, &cat, &amount, &note); err != nil {
						return err
					}
					total += amount
					line := fmt.Sprintf("%s · %s · %s", date, cat, agentstools.Idr(amount))
					if strings.TrimSpace(note) != "" {
						line += " · " + note
					}
					rows = append(rows, line)
				}
				return r.Err()
			})
			if err != nil {
				return "error: " + err.Error()
			}
			if len(rows) == 0 {
				return fmt.Sprintf("no expenses from %s to %s (exclusive)", from, to)
			}
			return strings.Join(rows, "\n") + fmt.Sprintf("\nTotal: %s", agentstools.Idr(total))
		},
	}
}
