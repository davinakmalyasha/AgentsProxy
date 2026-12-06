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

func init() { agentstools.Register("centrum", "void_kantin_sale", voidKantinSaleTool) }

var errSaleAlreadyVoided = errors.New("sale is already voided")

// void_kantin_sale mirrors the kantin voidSale endpoint: soft-void under
// a row lock (a repeat void is refused, never a double stock restore),
// restore stock only for tracked items, and write the void movements.
func voidKantinSaleTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "void_kantin_sale", Mutating: true,
		Description: "Void a kantin sale by id: marks it voided (stops counting as " +
			"revenue) and restores tracked stock. Owner only. Use only when the " +
			"user explicitly asks to void/cancel a canteen sale; find the sale " +
			"in Riwayat first. A voided sale cannot be voided again.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"sale_id":{"type":"string","description":"the kantin sale id"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				SaleID string `json:"sale_id"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.SaleID) == "" {
				return "error: sale_id required"
			}
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var live bool
				var total float64
				if err := tx.QueryRow(ctx,
					`SELECT voided_at IS NULL, total FROM sports_kantin_sales
					  WHERE id=$1::uuid AND tenant_id=$2 FOR UPDATE`,
					p.SaleID, tenantID).Scan(&live, &total); err != nil {
					return err
				}
				if !live {
					return errSaleAlreadyVoided
				}
				rows, err := tx.Query(ctx,
					`SELECT si.product_id::text, si.qty
					   FROM sports_kantin_sale_items si
					   JOIN sports_kantin_products pr ON pr.id = si.product_id AND pr.tenant_id = si.tenant_id
					  WHERE si.sale_id=$1::uuid AND si.product_id IS NOT NULL AND pr.track_stock`,
					p.SaleID)
				if err != nil {
					return err
				}
				var ids []string
				var qtys []int
				for rows.Next() {
					var id string
					var qty int
					if err := rows.Scan(&id, &qty); err != nil {
						rows.Close()
						return err
					}
					ids = append(ids, id)
					qtys = append(qtys, qty)
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
				if len(ids) > 0 {
					if _, err := tx.Exec(ctx,
						`UPDATE sports_kantin_products pr
						    SET stock = stock + x.qty
						   FROM unnest($1::uuid[], $2::int[]) AS x(id, qty)
						  WHERE pr.id = x.id AND pr.tenant_id = $3`,
						ids, qtys, tenantID); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx,
						`INSERT INTO sports_kantin_stock_movements (tenant_id, product_id, delta, reason, note)
						 SELECT $1, x.id, x.qty, 'void', 'void sale'
						   FROM unnest($2::uuid[], $3::int[]) AS x(id, qty)`,
						tenantID, ids, qtys); err != nil {
						return err
					}
				}
				_, err = tx.Exec(ctx,
					`UPDATE sports_kantin_sales SET voided_at=now(), voided_by=NULL WHERE id=$1::uuid AND tenant_id=$2`,
					p.SaleID, tenantID)
				return err
			})
			if err != nil {
				if errors.Is(err, errSaleAlreadyVoided) {
					return "error: sale is already voided"
				}
				if errors.Is(err, pgx.ErrNoRows) {
					return "error: sale not found"
				}
				return "error: " + err.Error()
			}
			return fmt.Sprintf("sale voided (id %s)", p.SaleID) +
				cardSuffix("sale", "Penjualan dibatalkan (void)", "", "ID: "+p.SaleID)
		},
	}
}
