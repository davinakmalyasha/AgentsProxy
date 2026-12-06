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

func init() { agentstools.Register("centrum", "search_member", searchMemberTool) }

// search_member exists because topup_member needs a member_id: without a
// lookup the model would have to guess or ask the owner for a UUID.
func searchMemberTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "search_member",
		Description: "Find members by name or phone (partial matches). Returns id, " +
			"name, phone, balance and status — use the id for topup_member. " +
			"Always search before topping up; never guess an id.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"member name, may be partial"},"phone":{"type":"string","description":"phone fragment"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Name  string `json:"name"`
				Phone string `json:"phone"`
			}
			_ = json.Unmarshal(args, &p)
			if strings.TrimSpace(p.Name) == "" && strings.TrimSpace(p.Phone) == "" {
				return "error: name or phone required"
			}
			var rows []string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				sql := `SELECT id::text, name, phone, balance, status
						  FROM sports_members
						 WHERE tenant_id=$1 AND deleted_at IS NULL`
				qargs := []any{tenantID}
				if p.Name != "" {
					qargs = append(qargs, "%"+p.Name+"%")
					sql += fmt.Sprintf(" AND name ILIKE $%d", len(qargs))
				}
				if core := phoneCore(p.Phone); core != "" {
					qargs = append(qargs, core)
					sql += fmt.Sprintf(" AND "+phoneDigitsSQL, "phone", fmt.Sprintf("$%d", len(qargs)))
				}
				sql += " ORDER BY name LIMIT 10"
				r, err := tx.Query(ctx, sql, qargs...)
				if err != nil {
					return err
				}
				defer r.Close()
				for r.Next() {
					var id, name, phone, status string
					var bal float64
					if err := r.Scan(&id, &name, &phone, &bal, &status); err != nil {
						return err
					}
					rows = append(rows, fmt.Sprintf("%s (id %s, phone %s): balance %s, %s",
						name, id, phone, agentstools.Idr(bal), status))
				}
				return r.Err()
			})
			if err != nil {
				return "error: " + err.Error()
			}
			if len(rows) == 0 {
				return "no member found with that name/phone"
			}
			return strings.Join(rows, "\n")
		},
	}
}
