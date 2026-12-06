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
	"time"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "update_expense", updateExpenseTool) }

// update_expense mirrors the expenses PATCH endpoint (owner-only there
// and here). Find the expense_id with list_expenses first.
func updateExpenseTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "update_expense", Mutating: true,
		Description: "Edit an expense: category, amount, note, or date. Owner only. " +
			"Find the expense_id with list_expenses first. Only fields you pass change.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"expense_id":{"type":"string"},"category":{"type":"string"},"amount":{"type":"number","description":"must be more than 0"},"note":{"type":"string"},"spent_at":{"type":"string","format":"date"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				ExpenseID string   `json:"expense_id"`
				Category  *string  `json:"category"`
				Amount    *float64 `json:"amount"`
				Note      *string  `json:"note"`
				SpentAt   *string  `json:"spent_at"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.ExpenseID) == "" {
				return "error: expense_id required (find it with list_expenses)"
			}
			if p.Amount != nil && *p.Amount <= 0 {
				return "error: amount must be > 0"
			}
			if p.SpentAt != nil {
				if _, err := time.Parse("2006-01-02", *p.SpentAt); err != nil {
					return "error: spent_at must be YYYY-MM-DD"
				}
			}
			sets := []string{}
			txargs := []any{}
			idx := 1
			add := func(col string, v any, cast string) {
				sets = append(sets, col+" = $"+strconv.Itoa(idx)+cast)
				txargs = append(txargs, v)
				idx++
			}
			if p.Category != nil {
				add("category", *p.Category, "")
			}
			if p.Amount != nil {
				add("amount", *p.Amount, "")
			}
			if p.Note != nil {
				add("note", *p.Note, "")
			}
			if p.SpentAt != nil {
				add("spent_at", *p.SpentAt, "::date")
			}
			if len(sets) == 0 {
				return "error: no fields to update"
			}
			txargs = append(txargs, strings.TrimSpace(p.ExpenseID), tenantID)
			sql := fmt.Sprintf("UPDATE sports_expenses SET %s WHERE id=$%d::uuid AND tenant_id=$%d AND deleted_at IS NULL",
				strings.Join(sets, ", "), idx, idx+1)
			var affected int64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				tag, err := tx.Exec(ctx, sql, txargs...)
				if err != nil {
					return err
				}
				affected = tag.RowsAffected()
				return nil
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return "error: expense not found"
				}
				return "error: " + err.Error()
			}
			if affected == 0 {
				return "error: expense not found"
			}
			return fmt.Sprintf("expense updated (id %s)", strings.TrimSpace(p.ExpenseID)) +
				cardSuffix("expense", "Pengeluaran diperbarui", "", "ID: "+strings.TrimSpace(p.ExpenseID))
		},
	}
}
