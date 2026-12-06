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

func init() { agentstools.Register("centrum", "unblock_court", unblockCourtTool) }

// unblock_court deletes a block row (mirrors the courtblocks DELETE).
// Find the block_id with list_blocks first — never guess.
func unblockCourtTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "unblock_court", Mutating: true,
		Description: "Remove a court block by id (from list_blocks), reopening the " +
			"slot for booking. Owner only. Use only when the user asks to cancel " +
			"a block/maintenance.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"block_id":{"type":"string","description":"the court block id, from list_blocks"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				BlockID string `json:"block_id"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.BlockID) == "" {
				return "error: block_id required (find it with list_blocks)"
			}
			var affected int64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				tag, err := tx.Exec(ctx,
					`DELETE FROM sports_court_blocks WHERE id=$1::uuid AND tenant_id=$2`,
					p.BlockID, tenantID)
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
				return "error: block not found"
			}
			return fmt.Sprintf("block removed (id %s)", p.BlockID) +
				cardSuffix("block", "Blokir dibuka", "", "ID: "+p.BlockID)
		},
	}
}
