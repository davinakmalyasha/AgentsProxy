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

func init() { agentstools.Register("dblessing", "get_vacant_rooms", getVacantRoomsTool) }

// getVacantRoomsTool reports VACANT counts per room type and floor
// for the public widget. Deliberately separate from the staff-only
// get_room_counts: the anon tier (caller-supplied tenant_id) gets
// vacancy numbers only — never occupied/other statuses, never room
// numbers, never tenant data.
func getVacantRoomsTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "get_vacant_rooms",
		Description: "Jumlah kamar kosong per tipe dan lantai D'Blessing Kost (data live). " +
			"Gunakan untuk pertanyaan ketersediaan kamar; jangan jawab dari ingatan.",
		Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
		Roles:      map[string]bool{"anon": true, "client": true, "pegawai": true, "penyewa": true},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var lines []string
			totalVacant := 0
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				rows, err := tx.Query(ctx, `
					SELECT rt.name, r.floor, COUNT(*)
					  FROM dblessing_rooms r
					  JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = r.tenant_id
					 WHERE r.tenant_id = $1 AND r.deleted_at IS NULL
					   AND rt.status = 'active' AND rt.deleted_at IS NULL
					   AND r.status = 'vacant'
					 GROUP BY rt.name, rt.sort_order, r.floor
					 ORDER BY rt.sort_order, r.floor`, tenantID)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var name string
					var floor, n int
					if err := rows.Scan(&name, &floor, &n); err != nil {
						return err
					}
					lines = append(lines, fmt.Sprintf("%s Lt.%d: %d kosong", name, floor, n))
					totalVacant += n
				}
				return rows.Err()
			})
			if err != nil {
				slog.Error("get_vacant_rooms failed", "tenant", tenantID, "err", err)
				return "error: gagal mengambil data ketersediaan"
			}
			if len(lines) == 0 {
				return "tidak ada kamar kosong saat ini"
			}
			return fmt.Sprintf("total %d kamar kosong. %s", totalVacant, strings.Join(lines, "; "))
		},
	}
}
