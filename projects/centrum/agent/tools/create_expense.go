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
	"time"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "create_expense", createExpenseTool) }

// create_expense mirrors the expenses create endpoint (WIB default date,
// category default "lainnya") with the same agent-side ceiling pattern
// as the payroll tool: a model typo must not write a fantasy expense.
func createExpenseTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "create_expense", Mutating: true,
		Description: "Record a venue expense (owner only). Use when the owner says " +
			"money was spent on operations: utilities, repairs, supplies. " +
			"Expenses feed net-profit reports immediately.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"category":{"type":"string","description":"operasional|listrik|perbaikan|lainnya, defaults to lainnya"},"amount":{"type":"number","description":"amount, must be more than 0"},"note":{"type":"string","description":"what it was for"},"spent_at":{"type":"string","format":"date","description":"date spent, defaults to today (WIB)"}},"required":["amount"]}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Category string  `json:"category"`
				Amount   float64 `json:"amount"`
				Note     string  `json:"note"`
				SpentAt  string  `json:"spent_at"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: invalid args: " + err.Error()
			}
			if p.Amount <= 0 {
				return "error: amount must be > 0"
			}
			if p.Amount > 100_000_000 {
				return "error: amount exceeds the 100,000,000 agent expense ceiling"
			}
			cat := strings.TrimSpace(p.Category)
			if cat == "" {
				cat = "lainnya"
			}
			spentAt := strings.TrimSpace(p.SpentAt)
			if spentAt == "" {
				spentAt = agentstools.WibNow().Format("2006-01-02")
			}
			if _, err := time.Parse("2006-01-02", spentAt); err != nil {
				return "error: spent_at must be YYYY-MM-DD"
			}
			var id string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx,
					`INSERT INTO sports_expenses (tenant_id, category, amount, note, spent_at)
					 VALUES ($1,$2,$3,$4,$5::date) RETURNING id::text`,
					tenantID, cat, p.Amount, p.Note, spentAt).Scan(&id)
			})
			if err != nil {
				return "error: " + err.Error()
			}
			return fmt.Sprintf("recorded expense %s %s on %s (id %s)", cat, agentstools.Idr(p.Amount), spentAt, id) +
				cardSuffix("expense", "Pengeluaran tercatat", cat,
					fmt.Sprintf("%s · %s", agentstools.Idr(p.Amount), spentAt))
		},
	}
}
