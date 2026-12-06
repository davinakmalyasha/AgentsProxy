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

func init() { agentstools.Register("centrum", "check_stock", checkStockTool) }

// check_stock reads the KANTIN product ledger (sports_kantin_products),
// the same table the POS and Stok pages use. It previously read
// sports_inventory, a parallel generic table no surface writes to —
// so the agent truthfully reported "no kantin stock recorded" while
// the canteen was fully stocked.
func checkStockTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "check_stock",
		Description: "Kantin product stock levels with low-stock flags. Use to check " +
			"before promising items; to change levels use adjust_stock. Set " +
			"low_only to list only items at/below their low-stock threshold.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"product name, may be partial"},"low_only":{"type":"boolean","description":"only items at or below low-stock threshold"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Name    string `json:"name"`
				LowOnly bool   `json:"low_only"`
			}
			_ = json.Unmarshal(args, &p)
			var rows []string
			var low []string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				sql := `SELECT name, stock, price, low_stock_threshold, track_stock
						  FROM sports_kantin_products
						 WHERE tenant_id=$1 AND is_active`
				qargs := []any{tenantID}
				if p.Name != "" {
					qargs = append(qargs, "%"+p.Name+"%")
					sql += fmt.Sprintf(" AND name ILIKE $%d", len(qargs))
				}
				if p.LowOnly {
					sql += " AND track_stock AND stock <= low_stock_threshold"
				}
				sql += " ORDER BY name LIMIT 50"
				r, err := tx.Query(ctx, sql, qargs...)
				if err != nil {
					return err
				}
				defer r.Close()
				for r.Next() {
					var name string
					var stock, thr int
					var price float64
					var track bool
					if err := r.Scan(&name, &stock, &price, &thr, &track); err != nil {
						return err
					}
					if !track {
						rows = append(rows, fmt.Sprintf("%s: tidak dilacak @ %s", name, agentstools.Idr(price)))
						continue
					}
					flag := ""
					if stock <= thr {
						flag = " (LOW)"
						low = append(low, name)
					}
					rows = append(rows, fmt.Sprintf("%s: %d%s @ %s", name, stock, flag, agentstools.Idr(price)))
				}
				return r.Err()
			})
			if err != nil {
				return "error: " + err.Error()
			}
			if len(rows) == 0 {
				if p.LowOnly {
					return "no low-stock items"
				}
				return "no kantin products found"
			}
			out := strings.Join(rows, "\n")
			if len(low) > 0 && !p.LowOnly {
				out += fmt.Sprintf("\nLow stock: %s", strings.Join(low, ", "))
			}
			return out
		},
	}
}
