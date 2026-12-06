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

func init() { agentstools.Register("centrum", "adjust_stock", adjustStockTool) }

// adjust_stock writes the kantin ledger — the same guarded UPDATE +
// movement row the Stok page's adjust endpoint performs
// (sports_kantin_products + sports_kantin_stock_movements). It
// previously updated sports_inventory, which no surface reads, so
// agent adjustments were invisible to the POS/Stok pages.
func adjustStockTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "adjust_stock", Mutating: true,
		Description: "Change a kantin product's stock level (restock, delivery, or " +
			"physical stock-take correction). Identify the product by product_name " +
			"(preferred — resolve it here) or product_id. Use delta for a signed " +
			"change, or count to set the level to a physically counted number. " +
			"Use only on explicit stock instructions; to inspect use check_stock.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"product_id":{"type":"string","description":"product id, from check_stock when known"},"product_name":{"type":"string","description":"product name, may be partial; resolved server-side"},"delta":{"type":"integer","description":"signed change to stock (additive mode)"},"count":{"type":"integer","description":"set stock to this counted level (stock-take mode), must be >= 0"},"reason":{"type":"string","description":"restock|delivery|correction|damage, defaults to correction"},"note":{"type":"string","description":"optional note stored on the movement"}},"required":[]}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				ProductID   string `json:"product_id"`
				ProductName string `json:"product_name"`
				Delta       int    `json:"delta"`
				Count       *int   `json:"count"`
				Reason      string `json:"reason"`
				Note        string `json:"note"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: invalid args: " + err.Error()
			}
			if strings.TrimSpace(p.ProductID) == "" && strings.TrimSpace(p.ProductName) == "" {
				return "error: product_id or product_name required"
			}
			if p.Count != nil {
				if *p.Count < 0 {
					return "error: count must be >= 0"
				}
			} else if p.Delta == 0 {
				return "error: delta must be non-zero (or pass count for a stock-take)"
			}
			reason := strings.TrimSpace(p.Reason)
			if reason == "" {
				reason = "correction"
			}

			var (
				productName string
				newStock    int
			)
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				// Resolve the product: id wins when given; a name must
				// resolve to exactly one active product or the model
				// is told the candidates instead of guessing.
				productID := strings.TrimSpace(p.ProductID)
				if productID == "" {
					rows, err := tx.Query(ctx,
						`SELECT id::text, name FROM sports_kantin_products
						  WHERE tenant_id=$1 AND is_active AND name ILIKE $2
						  ORDER BY name LIMIT 6`,
						tenantID, "%"+strings.TrimSpace(p.ProductName)+"%")
					if err != nil {
						return err
					}
					defer rows.Close()
					var candidates []string
					for rows.Next() {
						var id, name string
						if err := rows.Scan(&id, &name); err != nil {
							return err
						}
						candidates = append(candidates, name)
						productID = id
						productName = name
					}
					if err := rows.Err(); err != nil {
						return err
					}
					if len(candidates) == 0 {
						return errors.New("product not found by that name")
					}
					if len(candidates) > 1 {
						return fmt.Errorf("ambiguous product name, matches: %s — ask which one", strings.Join(candidates, ", "))
					}
				}

				if p.Count != nil {
					var prev int
					var track bool
					if err := tx.QueryRow(ctx,
						`SELECT name, stock, track_stock FROM sports_kantin_products
						  WHERE id=$1::uuid AND tenant_id=$2 AND is_active FOR UPDATE`,
						productID, tenantID).Scan(&productName, &prev, &track); err != nil {
						return err
					}
					if !track {
						return errors.New("product does not track stock; refusing to invent a level")
					}
					if err := tx.QueryRow(ctx,
						`UPDATE sports_kantin_products SET stock=$1
						  WHERE id=$2::uuid AND tenant_id=$3 RETURNING stock`,
						*p.Count, productID, tenantID).Scan(&newStock); err != nil {
						return err
					}
					if delta := *p.Count - prev; delta != 0 {
						if _, err := tx.Exec(ctx,
							`INSERT INTO sports_kantin_stock_movements (tenant_id, product_id, delta, reason, note)
							 VALUES ($1,$2::uuid,$3,$4,$5)`,
							tenantID, productID, delta, reason, p.Note); err != nil {
							return err
						}
					}
					return nil
				}

				if err := tx.QueryRow(ctx,
					`UPDATE sports_kantin_products
					    SET stock = stock + $1
					  WHERE id=$2::uuid AND tenant_id=$3 AND is_active AND track_stock AND stock + $1 >= 0
					  RETURNING name, stock`,
					p.Delta, productID, tenantID).Scan(&productName, &newStock); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return errors.New("insufficient stock, product not found, or product does not track stock")
					}
					return err
				}
				_, err := tx.Exec(ctx,
					`INSERT INTO sports_kantin_stock_movements (tenant_id, product_id, delta, reason, note)
					 VALUES ($1,$2::uuid,$3,$4,$5)`,
					tenantID, productID, p.Delta, reason, p.Note)
				return err
			})
			if err != nil {
				return "error: " + err.Error()
			}
			return fmt.Sprintf("%s: new quantity %d", productName, newStock) +
				cardSuffix("stock", "Stok diperbarui", "", fmt.Sprintf("%s: %d", productName, newStock))
		},
	}
}
