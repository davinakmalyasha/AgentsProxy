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
	"time"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "update_block", updateBlockTool) }

// update_block mirrors the courtblocks PATCH endpoint (owner-only),
// with the merged start<end validation the HTTP handler lacks: the
// existing row is read first so a one-sided time edit cannot create
// an inverted block.
func updateBlockTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "update_block", Mutating: true,
		Description: "Edit a court block: date, start/end time, or reason. Owner " +
			"only. Find the block_id with list_blocks first. To reopen the " +
			"slot entirely use unblock_court instead.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"block_id":{"type":"string"},"block_date":{"type":"string","format":"date"},"start_time":{"type":"string","description":"HH:MM"},"end_time":{"type":"string","description":"HH:MM"},"reason":{"type":"string"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				BlockID   string  `json:"block_id"`
				BlockDate *string `json:"block_date"`
				StartTime *string `json:"start_time"`
				EndTime   *string `json:"end_time"`
				Reason    *string `json:"reason"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.BlockID) == "" {
				return "error: block_id required (find it with list_blocks)"
			}
			if p.BlockDate != nil {
				if _, err := time.Parse("2006-01-02", *p.BlockDate); err != nil {
					return "error: block_date must be YYYY-MM-DD"
				}
			}
			normT := func(s string) string {
				parts := strings.Split(strings.TrimSpace(s), ":")
				if len(parts) >= 2 {
					return parts[0] + ":" + parts[1]
				}
				return strings.TrimSpace(s)
			}
			var affected int64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var curStart, curEnd string
				if err := tx.QueryRow(ctx,
					`SELECT start_time::text, end_time::text FROM sports_court_blocks
					  WHERE id=$1::uuid AND tenant_id=$2 FOR UPDATE`,
					strings.TrimSpace(p.BlockID), tenantID).Scan(&curStart, &curEnd); err != nil {
					return err
				}
				finalStart, finalEnd := normT(curStart), normT(curEnd)
				if p.StartTime != nil {
					finalStart = normT(*p.StartTime)
				}
				if p.EndTime != nil {
					finalEnd = normT(*p.EndTime)
				}
				if finalEnd <= finalStart {
					return errors.New("end_time must be after start_time")
				}
				sets := []string{}
				txargs := []any{}
				idx := 1
				add := func(col string, v any, cast string) {
					sets = append(sets, col+" = $"+strconv.Itoa(idx)+cast)
					txargs = append(txargs, v)
					idx++
				}
				if p.BlockDate != nil {
					add("block_date", *p.BlockDate, "::date")
				}
				if p.StartTime != nil {
					add("start_time", finalStart, "::time")
				}
				if p.EndTime != nil {
					add("end_time", finalEnd, "::time")
				}
				if p.Reason != nil {
					add("reason", *p.Reason, "")
				}
				if len(sets) == 0 {
					return errors.New("no fields to update")
				}
				txargs = append(txargs, strings.TrimSpace(p.BlockID), tenantID)
				sql := fmt.Sprintf("UPDATE sports_court_blocks SET %s WHERE id=$%d::uuid AND tenant_id=$%d",
					strings.Join(sets, ", "), idx, idx+1)
				tag, err := tx.Exec(ctx, sql, txargs...)
				if err != nil {
					return err
				}
				affected = tag.RowsAffected()
				return nil
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return "error: block not found"
				}
				return "error: " + err.Error()
			}
			if affected == 0 {
				return "error: block not found"
			}
			return fmt.Sprintf("block updated (id %s)", strings.TrimSpace(p.BlockID)) +
				cardSuffix("block", "Blokir diperbarui", "", "ID: "+strings.TrimSpace(p.BlockID))
		},
	}
}
