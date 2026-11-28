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
	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "topup_member", topupMemberTool) }

func topupMemberTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "topup_member", Mutating: true,
		Description: "Add balance to a member. Use only on explicit top-up instructions.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"member_id":{"type":"string","description":"the member id"},"amount":{"type":"number","description":"amount, must be more than 0"}},"required":["member_id","amount"]}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				MemberID string  `json:"member_id"`
				Amount   float64 `json:"amount"`
			}
			if err := json.Unmarshal(args, &p); err != nil || p.MemberID == "" {
				return "error: member_id and amount required"
			}
			if p.Amount <= 0 {
				return "error: amount must be > 0"
			}
			// A model-generated argument must not be able to credit an
			// arbitrary amount. This is a safety ceiling, not a business
			// limit; above it the owner must use the manual top-up flow.
			if p.Amount > 10_000_000 {
				return "error: amount exceeds the 10,000,000 agent top-up ceiling"
			}
			// Same ledger path as the HTTP topup: every credit inserts a
			// ledger row in the same transaction as the balance update, so
			// agent topups are auditable exactly like form topups. No
			// idempotency key here (the model cannot mint stable keys);
			// the row records the credit with a NULL key.
			var bal float64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx,
					`INSERT INTO sports_member_topups (tenant_id, member_id, amount, idempotency_key)
					 VALUES ($1,$2::uuid,$3,NULL)`,
					tenantID, p.MemberID, p.Amount); err != nil {
					return err
				}
				return tx.QueryRow(ctx,
					`UPDATE sports_members SET balance = balance + $1, updated_at=now()
					  WHERE id=$2::uuid AND tenant_id=$3 AND deleted_at IS NULL RETURNING balance`,
					p.Amount, p.MemberID, tenantID).Scan(&bal)
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return "error: member not found"
				}
				return "error: " + err.Error()
			}
			return fmt.Sprintf("new balance: %.2f", bal)
		},
	}
}
