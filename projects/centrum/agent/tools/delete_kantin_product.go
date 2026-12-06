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

func init() { agentstools.Register("centrum", "delete_kantin_product", deleteKantinProductTool) }

// delete_kantin_product mirrors the kantin delProduct endpoint:
// deactivation (is_active=false), never a DELETE — sale history and the
// stock ledger stay intact. Owner only, like the endpoint.
func deleteKantinProductTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "delete_kantin_product", Mutating: true,
		Description: "Remove a product from the POS by deactivating it (history and " +
			"stock ledger are kept). Owner only. Identify by product_name or " +
			"product_id; check_stock afterward confirms it is gone from sale.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"product_id":{"type":"string"},"product_name":{"type":"string","description":"partial name, resolved server-side"}},"required":[]}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				ProductID   string `json:"product_id"`
				ProductName string `json:"product_name"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: invalid args: " + err.Error()
			}
			if strings.TrimSpace(p.ProductID) == "" && strings.TrimSpace(p.ProductName) == "" {
				return "error: product_id or product_name required"
			}
			productID := strings.TrimSpace(p.ProductID)
			var prodName string
			var affected int64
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
				tag, err := tx.Exec(ctx,
					`UPDATE sports_kantin_products SET is_active = false
					  WHERE id=$1::uuid AND tenant_id=$2 AND is_active`,
					productID, tenantID)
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
				return "error: product not found (already inactive?)"
			}
			return fmt.Sprintf("product deactivated: %s (id %s)", prodName, productID) +
				cardSuffix("product", "Produk dinonaktifkan", prodName, "ID: "+productID)
		},
	}
}
