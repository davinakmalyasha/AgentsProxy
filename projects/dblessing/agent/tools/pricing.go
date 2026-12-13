package dblessingkost

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("dblessing", "get_room_pricing", getRoomPricingTool) }

// getRoomPricingTool is the public-widget price source of truth:
// active room types with monthly prices, server-read on every call.
// Admitted to anon (landing widget) by explicit Roles — occupancy
// exists on get_vacant_rooms, prices here.
func getRoomPricingTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "get_room_pricing",
		Description: "Harga sewa bulanan per tipe kamar D'Blessing Kost (data live dari database). " +
			"Selalu gunakan tool ini untuk pertanyaan harga; jangan sebut angka dari ingatan.",
		Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
		Roles:      map[string]bool{"anon": true, "client": true, "pegawai": true, "penyewa": true},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var lines []string
			var starting *int64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				rows, err := tx.Query(ctx, `
					SELECT name, base_price_idr, capacity
					  FROM dblessing_room_types
					 WHERE tenant_id = $1 AND status = 'active' AND deleted_at IS NULL
					 ORDER BY sort_order, name`, tenantID)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var name string
					var price int64
					var capacity int
					if err := rows.Scan(&name, &price, &capacity); err != nil {
						return err
					}
					lines = append(lines, fmt.Sprintf("%s: Rp%d/bulan (kapasitas %d)", name, price, capacity))
					if starting == nil || price < *starting {
						v := price
						starting = &v
					}
				}
				return rows.Err()
			})
			if err != nil {
				slog.Error("get_room_pricing failed", "tenant", tenantID, "err", err)
				return "error: gagal mengambil data harga"
			}
			if len(lines) == 0 {
				return "belum ada tipe kamar dengan harga terdaftar"
			}
			return fmt.Sprintf("mulai Rp%d/bulan. %s", *starting, strings.Join(lines, "; "))
		},
	}
}
