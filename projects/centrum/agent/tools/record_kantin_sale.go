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

func init() { agentstools.Register("centrum", "record_kantin_sale", recordKantinSaleTool) }

type kantinSaleItem struct {
	ProductID   string `json:"product_id"`
	ProductName string `json:"product_name"`
	Qty         int    `json:"qty"`
}

// record_kantin_sale mirrors the kantin createSale endpoint: server-side
// pricing from the product rows, aggregated stock guard, set-based line
// insert + guarded stock decrement + movement rows + total summed from
// the inserted lines. recorded_by stays NULL for agent calls (no staff
// identity reaches tools); idempotency_key dedups retries.
func recordKantinSaleTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "record_kantin_sale", Mutating: true,
		Description: "Record a kantin sale (POS transaction): items with quantities, " +
			"priced from the product catalogue server-side — never quote a total " +
			"the tool did not compute. Identify products by product_name " +
			"(resolved server-side) or product_id. Tracked stock is decremented " +
			"and movements are written; insufficient stock refuses the whole sale.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"items":{"type":"array","minItems":1,"maxItems":50,"items":{"type":"object","properties":{"product_id":{"type":"string"},"product_name":{"type":"string"},"qty":{"type":"integer","minimum":1,"maximum":99}},"required":["qty"]}},"method":{"type":"string","description":"cash|qris, defaults to cash"},"customer_name":{"type":"string"},"note":{"type":"string"},"booking_id":{"type":"string","description":"optional linked booking id"},"idempotency_key":{"type":"string","description":"optional unique key per sale; a repeated key returns the original sale"}},"required":["items"]}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Items          []kantinSaleItem `json:"items"`
				Method         string           `json:"method"`
				CustomerName   string           `json:"customer_name"`
				Note           string           `json:"note"`
				BookingID      string           `json:"booking_id"`
				IdempotencyKey string           `json:"idempotency_key"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: invalid args: " + err.Error()
			}
			if len(p.Items) == 0 {
				return "error: items required"
			}
			if len(p.Items) > 50 {
				return "error: too many items (max 50)"
			}
			method := strings.TrimSpace(p.Method)
			if method == "" {
				method = "cash"
			}
			if method != "cash" && method != "qris" {
				return "error: method must be cash or qris"
			}
			for _, it := range p.Items {
				if it.Qty < 1 || it.Qty > 99 {
					return "error: qty must be 1-99 per item"
				}
				if strings.TrimSpace(it.ProductID) == "" && strings.TrimSpace(it.ProductName) == "" {
					return "error: each item needs product_id or product_name"
				}
			}
			idem := strings.TrimSpace(p.IdempotencyKey)

			var saleID string
			var total float64
			deduplicated := false
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				if idem != "" {
					var existingID string
					var existingTotal float64
					qerr := tx.QueryRow(ctx,
						`SELECT id::text, total FROM sports_kantin_sales WHERE tenant_id=$1 AND idempotency_key=$2`,
						tenantID, idem).Scan(&existingID, &existingTotal)
					if qerr == nil {
						saleID, total, deduplicated = existingID, existingTotal, true
						return nil
					}
					if !errors.Is(qerr, pgx.ErrNoRows) {
						return qerr
					}
				}
				// Resolve names to ids (unique partial match per item).
				ids := make([]string, len(p.Items))
				for i, it := range p.Items {
					id := strings.TrimSpace(it.ProductID)
					if id == "" {
						rows, err := tx.Query(ctx,
							`SELECT id::text, name FROM sports_kantin_products
							  WHERE tenant_id=$1 AND is_active AND name ILIKE $2
							  ORDER BY name LIMIT 6`,
							tenantID, "%"+strings.TrimSpace(it.ProductName)+"%")
						if err != nil {
							return err
						}
						var candidates []string
						for rows.Next() {
							var pid, name string
							if err := rows.Scan(&pid, &name); err != nil {
								rows.Close()
								return err
							}
							candidates = append(candidates, name)
							id = pid
						}
						rows.Close()
						if err := rows.Err(); err != nil {
							return err
						}
						if len(candidates) == 0 {
							return fmt.Errorf("product not found: %s", it.ProductName)
						}
						if len(candidates) > 1 {
							return fmt.Errorf("ambiguous product name %q, matches: %s — ask which one", it.ProductName, strings.Join(candidates, ", "))
						}
					}
					ids[i] = id
				}
				qtys := make([]int32, len(p.Items))
				for i, it := range p.Items {
					qtys[i] = int32(it.Qty)
				}

				type prod struct {
					name  string
					price float64
					cost  float64
					track bool
					stock int
				}
				prods := make(map[string]prod, len(ids))
				rows, err := tx.Query(ctx,
					`SELECT id::text, name, price, cost_price, track_stock, stock
					   FROM sports_kantin_products
					  WHERE id = ANY($1::uuid[]) AND tenant_id=$2 AND is_active`,
					ids, tenantID)
				if err != nil {
					return err
				}
				for rows.Next() {
					var id string
					var pr prod
					if err := rows.Scan(&id, &pr.name, &pr.price, &pr.cost, &pr.track, &pr.stock); err != nil {
						rows.Close()
						return err
					}
					prods[id] = pr
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
				need := make(map[string]int, len(prods))
				for i, it := range p.Items {
					if _, ok := prods[ids[i]]; !ok {
						return fmt.Errorf("product not found: %s", ids[i])
					}
					need[ids[i]] += it.Qty
				}
				for pid, qty := range need {
					if prods[pid].track && prods[pid].stock < qty {
						return fmt.Errorf("out of stock: %s", prods[pid].name)
					}
				}

				if err := tx.QueryRow(ctx,
					`INSERT INTO sports_kantin_sales (tenant_id, total, method, customer_name, note, booking_id, recorded_by, idempotency_key)
					 VALUES ($1,0,$2,$3,$4,NULLIF($5,'')::uuid,NULL,NULLIF($6,'')) RETURNING id::text`,
					tenantID, method, p.CustomerName, p.Note, strings.TrimSpace(p.BookingID), idem).Scan(&saleID); err != nil {
					return err
				}
				tag, err := tx.Exec(ctx,
					`INSERT INTO sports_kantin_sale_items (tenant_id, sale_id, product_id, product_name, qty, unit_price, unit_cost)
					 SELECT $1, $2::uuid, p.id, p.name, x.qty, p.price, p.cost_price
					   FROM unnest($3::uuid[], $4::int[]) AS x(id, qty)
					   JOIN sports_kantin_products p ON p.id = x.id AND p.tenant_id = $1 AND p.is_active`,
					tenantID, saleID, ids, qtys)
				if err != nil {
					return err
				}
				if tag.RowsAffected() != int64(len(p.Items)) {
					return errors.New("product not found: changed during sale")
				}

				var stockIDs []string
				var stockQtys []int32
				for pid, qty := range need {
					if prods[pid].track {
						stockIDs = append(stockIDs, pid)
						stockQtys = append(stockQtys, int32(qty))
					}
				}
				if len(stockIDs) > 0 {
					tag, err := tx.Exec(ctx,
						`UPDATE sports_kantin_products p
						    SET stock = p.stock - x.qty
						   FROM unnest($1::uuid[], $2::int[]) AS x(id, qty)
						  WHERE p.id = x.id AND p.tenant_id = $3 AND p.track_stock AND p.stock >= x.qty`,
						stockIDs, stockQtys, tenantID)
					if err != nil {
						return err
					}
					if tag.RowsAffected() != int64(len(stockIDs)) {
						return errors.New("out of stock: stock changed during sale")
					}
					if _, err := tx.Exec(ctx,
						`INSERT INTO sports_kantin_stock_movements (tenant_id, product_id, delta, reason)
						 SELECT $1, x.id, -x.qty, 'sale'
						   FROM unnest($2::uuid[], $3::int[]) AS x(id, qty)`,
						tenantID, stockIDs, stockQtys); err != nil {
						return err
					}
				}
				return tx.QueryRow(ctx,
					`UPDATE sports_kantin_sales SET total = (
						SELECT COALESCE(SUM(unit_price * qty), 0)
						  FROM sports_kantin_sale_items WHERE sale_id = $2::uuid
					) WHERE id = $2::uuid AND tenant_id = $1 RETURNING total`,
					tenantID, saleID).Scan(&total)
			})
			if err != nil {
				if idem != "" && records.IsUniqueViolation(err) {
					var existingID string
					var existingTotal float64
					qerr := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
						return tx.QueryRow(ctx,
							`SELECT id::text, total FROM sports_kantin_sales WHERE tenant_id=$1 AND idempotency_key=$2`,
							tenantID, idem).Scan(&existingID, &existingTotal)
					})
					if qerr == nil {
						return fmt.Sprintf("sale already recorded: %s (id %s)", agentstools.Idr(existingTotal), existingID)
					}
				}
				return "error: " + err.Error()
			}
			if deduplicated {
				return fmt.Sprintf("sale already recorded: %s (id %s)", agentstools.Idr(total), saleID)
			}
			lines := make([]string, 0, len(p.Items))
			for _, it := range p.Items {
				lines = append(lines, fmt.Sprintf("%d × %s", it.Qty, strings.TrimSpace(it.ProductName)))
			}
			return fmt.Sprintf("recorded kantin sale %s via %s (id %s)", agentstools.Idr(total), method, saleID) +
				cardSuffix("sale", "Penjualan kantin tercatat", method,
					append(lines, "Total: "+agentstools.Idr(total))...)
		},
	}
}
