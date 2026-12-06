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

func init() { agentstools.Register("centrum", "register_member", registerMemberTool) }

// register_member mirrors the members create endpoint. A starting
// balance is just the member row's balance — for ledgered top-ups use
// topup_member after search_member finds the id.
func registerMemberTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "register_member", Mutating: true,
		Description: "Register a new venue member (name + phone, optional starting " +
			"balance). Use when staff ask to add someone as a member. Check " +
			"search_member first to avoid duplicates.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"},"phone":{"type":"string"},"balance":{"type":"number","description":"starting balance, defaults to 0, must be >= 0"}},"required":["name"]}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Name    string  `json:"name"`
				Phone   string  `json:"phone"`
				Balance float64 `json:"balance"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.Name) == "" {
				return "error: name required"
			}
			if p.Balance < 0 {
				return "error: balance must be >= 0"
			}
			var id string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx,
					`INSERT INTO sports_members (tenant_id, name, phone, balance, status)
					 VALUES ($1,$2,$3,$4,'active') RETURNING id::text`,
					tenantID, strings.TrimSpace(p.Name), strings.TrimSpace(p.Phone), p.Balance).Scan(&id)
			})
			if err != nil {
				return "error: " + err.Error()
			}
			return fmt.Sprintf("registered member %s (id %s, balance %s)", strings.TrimSpace(p.Name), id, agentstools.Idr(p.Balance)) +
				cardSuffix("member", "Member terdaftar", strings.TrimSpace(p.Name),
					"Saldo awal: "+agentstools.Idr(p.Balance))
		},
	}
}
