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

func init() { agentstools.Register("centrum", "create_kantin_product", createKantinProductTool) }

// create_kantin_product mirrors the kantin createProduct endpoint:
// same defaults (category "lainnya", low-stock threshold 5) so a product
// registered by chat behaves exactly like one registered in Produk.
func createKantinProductTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "create_kantin_product", Mutating: true,
		Description: "Create a new kantin product. Use when the owner/staff asks to " +
			"add a product to the canteen menu. track_stock=true for items whose " +
			"units are counted (shuttlecocks, snacks); false for untracked items " +
			"(drinks sold by the glass).",
		Parameters: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"product name"},"category":{"type":"string","description":"category, defaults to lainnya"},"price":{"type":"number","description":"selling price, >= 0"},"cost_price":{"type":"number","description":"cost price, >= 0"},"track_stock":{"type":"boolean","description":"whether units are counted"},"stock":{"type":"integer","description":"initial stock when track_stock is true"},"low_stock_threshold":{"type":"integer","description":"low-stock flag threshold, defaults to 5"}},"required":["name","price"]}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Name              string  `json:"name"`
				Category          string  `json:"category"`
				Price             float64 `json:"price"`
				CostPrice         float64 `json:"cost_price"`
				TrackStock        bool    `json:"track_stock"`
				Stock             int     `json:"stock"`
				LowStockThreshold *int    `json:"low_stock_threshold"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.Name) == "" {
				return "error: name and price required"
			}
			if p.Price < 0 || p.CostPrice < 0 {
				return "error: price/cost must be >= 0"
			}
			if p.Stock < 0 {
				return "error: stock must be >= 0"
			}
			cat := strings.TrimSpace(p.Category)
			if cat == "" {
				cat = "lainnya"
			}
			thr := 5
			if p.LowStockThreshold != nil {
				thr = *p.LowStockThreshold
			}
			var id string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx,
					`INSERT INTO sports_kantin_products (tenant_id, name, category, price, cost_price, track_stock, stock, low_stock_threshold, sort_order)
					 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,0) RETURNING id::text`,
					tenantID, strings.TrimSpace(p.Name), cat, p.Price, p.CostPrice, p.TrackStock, p.Stock, thr).Scan(&id)
			})
			if err != nil {
				return "error: " + err.Error()
			}
			stockNote := ""
			if p.TrackStock {
				stockNote = fmt.Sprintf(", stock %d", p.Stock)
			}
			return fmt.Sprintf("created product %s @ %s%s (id %s)", strings.TrimSpace(p.Name), agentstools.Idr(p.Price), stockNote, id) +
				cardSuffix("product", "Produk baru", cat,
					fmt.Sprintf("%s · %s", strings.TrimSpace(p.Name), agentstools.Idr(p.Price)))
		},
	}
}
