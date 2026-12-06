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

func init() { agentstools.Register("centrum", "delete_expense", deleteExpenseTool) }

// delete_expense mirrors the expenses DELETE endpoint: tombstone the
// row (deleted_at + deleted_by) so lists/totals/profit exclude it.
// Owner only. Find the expense_id with list_expenses first.
func deleteExpenseTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "delete_expense", Mutating: true,
		Description: "Delete an expense by id (tombstone — totals and profit stop " +
			"counting it). Owner only. Find the expense_id with list_expenses first.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"expense_id":{"type":"string","description":"the expense id, from list_expenses"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				ExpenseID string `json:"expense_id"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.ExpenseID) == "" {
				return "error: expense_id required (find it with list_expenses)"
			}
			var affected int64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				tag, err := tx.Exec(ctx,
					`UPDATE sports_expenses SET deleted_at = now(), deleted_by = ''
					  WHERE id=$1::uuid AND tenant_id=$2 AND deleted_at IS NULL`,
					strings.TrimSpace(p.ExpenseID), tenantID)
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
				return "error: expense not found (already deleted?)"
			}
			return fmt.Sprintf("expense deleted (id %s)", strings.TrimSpace(p.ExpenseID)) +
				cardSuffix("expense", "Pengeluaran dihapus", "", "ID: "+strings.TrimSpace(p.ExpenseID))
		},
	}
}
