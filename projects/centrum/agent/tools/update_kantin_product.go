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

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "update_kantin_product", updateKantinProductTool) }

// update_kantin_product mirrors the kantin patchProduct endpoint
// (name/category/price/cost/track/threshold/is_active), identifying the
// product by id or unique partial name. Stock level changes go through
// adjust_stock (movement ledger), never this tool.
func updateKantinProductTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "update_kantin_product", Mutating: true,
		Description: "Edit a kantin product: rename, category, price, cost, tracked " +
			"flag, low-stock threshold, or active flag. Identify by product_name " +
			"or product_id. Only fields you pass change. To remove a product " +
			"from the POS entirely use delete_kantin_product (owner).",
		Parameters: json.RawMessage(`{"type":"object","properties":{"product_id":{"type":"string"},"product_name":{"type":"string","description":"partial name, resolved server-side"},"name":{"type":"string"},"category":{"type":"string"},"price":{"type":"number","description":">= 0"},"cost_price":{"type":"number","description":">= 0"},"track_stock":{"type":"boolean"},"low_stock_threshold":{"type":"integer"},"is_active":{"type":"boolean"}},"required":[]}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				ProductID         string   `json:"product_id"`
				ProductName       string   `json:"product_name"`
				Name              *string  `json:"name"`
				Category          *string  `json:"category"`
				Price             *float64 `json:"price"`
				CostPrice         *float64 `json:"cost_price"`
				TrackStock        *bool    `json:"track_stock"`
				LowStockThreshold *int     `json:"low_stock_threshold"`
				IsActive          *bool    `json:"is_active"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: invalid args: " + err.Error()
			}
			if strings.TrimSpace(p.ProductID) == "" && strings.TrimSpace(p.ProductName) == "" {
				return "error: product_id or product_name required"
			}
			if p.Price != nil && *p.Price < 0 {
				return "error: price must be >= 0"
			}
			if p.CostPrice != nil && *p.CostPrice < 0 {
				return "error: cost must be >= 0"
			}
			productID := strings.TrimSpace(p.ProductID)
			var affected int64
			var prodName string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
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
						prodName = name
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
				sets := []string{}
				txargs := []any{}
				idx := 1
				add := func(col string, v any) {
					sets = append(sets, col+" = $"+strconv.Itoa(idx))
					txargs = append(txargs, v)
					idx++
				}
				if p.Name != nil {
					add("name", *p.Name)
				}
				if p.Category != nil {
					add("category", *p.Category)
				}
				if p.Price != nil {
					add("price", *p.Price)
				}
				if p.CostPrice != nil {
					add("cost_price", *p.CostPrice)
				}
				if p.TrackStock != nil {
					add("track_stock", *p.TrackStock)
				}
				if p.LowStockThreshold != nil {
					add("low_stock_threshold", *p.LowStockThreshold)
				}
				if p.IsActive != nil {
					add("is_active", *p.IsActive)
				}
				if len(sets) == 0 {
					return errors.New("no fields to update")
				}
				txargs = append(txargs, productID, tenantID)
				sql := fmt.Sprintf("UPDATE sports_kantin_products SET %s WHERE id=$%d::uuid AND tenant_id=$%d RETURNING name",
					strings.Join(sets, ", "), idx, idx+1)
				err := tx.QueryRow(ctx, sql, txargs...).Scan(&prodName)
				if err != nil {
					return err
				}
				affected = 1
				return nil
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return "error: product not found"
				}
				return "error: " + err.Error()
			}
			if affected == 0 {
				return "error: product not found"
			}
			return fmt.Sprintf("product updated: %s (id %s)", prodName, productID) +
				cardSuffix("product", "Produk diperbarui", prodName, "ID: "+productID)
		},
	}
}
