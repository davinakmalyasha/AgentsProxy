// Package dblessingkost implements D'Blessing Kost's agent tools.
//
// One file per tool. Each file is self-contained: the Args shape, the
// description the model sees, and the Run function that executes it.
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

func init() { agentstools.Register("dblessing", "get_room_counts", getRoomCountsTool) }

// getRoomCountsTool reports physical room counts grouped by floor and
// status. Read-only; staff tiers only (owner always sees every tool,
// pegawai/client are admitted explicitly via Roles, anon is excluded
// so the public widget can never enumerate the building).
func getRoomCountsTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "get_room_counts",
		Description: "Jumlah kamar per lantai dan status (vacant/occupied/maintenance/" +
			"cleaning/reserved). Gunakan untuk pertanyaan okupansi dan ketersediaan; " +
			"jangan jawab dari ingatan.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"floor":{"type":"integer","minimum":1,"description":"Filter satu lantai (opsional)"}}}`),
		Roles:      map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Floor *int `json:"floor"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &p); err != nil {
					return "error: invalid arguments"
				}
			}
			if p.Floor != nil && *p.Floor < 1 {
				return "error: floor must be >= 1"
			}
			q := `SELECT floor, status, COUNT(*) FROM dblessing_rooms
				   WHERE tenant_id = $1 AND deleted_at IS NULL`
			sqlArgs := []any{tenantID}
			if p.Floor != nil {
				q += ` AND floor = $2`
				sqlArgs = append(sqlArgs, *p.Floor)
			}
			q += ` GROUP BY floor, status ORDER BY floor, status`
			var lines []string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				rows, err := tx.Query(ctx, q, sqlArgs...)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var floor int
					var status string
					var n int
					if err := rows.Scan(&floor, &status, &n); err != nil {
						return err
					}
					lines = append(lines, fmt.Sprintf("Lt.%d %s: %d", floor, status, n))
				}
				return rows.Err()
			})
			if err != nil {
				// Log the real error server-side; the model/user
				// gets a generic failure, never raw DB errors.
				slog.Error("get_room_counts failed", "tenant", tenantID, "err", err)
				return "error: gagal mengambil data kamar"
			}
			if len(lines) == 0 {
				return "tidak ada kamar terdaftar"
			}
			return strings.Join(lines, "; ")
		},
	}
}
