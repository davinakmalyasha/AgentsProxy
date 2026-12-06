// Package centrumbadminton implements Centrum Badminton's agent tools.
//
// One file per tool. Each file is self-contained: the Args shape, the
// description the model sees, and the Run function that executes it.
package centrumbadminton

import (
	"context"
	"encoding/json"
	"fmt"
	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"strings"
)

func init() { agentstools.Register("centrum", "record_staff_payment", recordStaffPaymentTool) }

func recordStaffPaymentTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "record_staff_payment", Mutating: true,
		Description: "Record a staff payment in the ledger (no real money moves). " +
			"Use only on explicit payroll instructions.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"staff_name":{"type":"string","description":"staff name"},"amount":{"type":"number","description":"amount, must be more than 0"},"paid_at":{"type":"string","format":"date","description":"date paid, defaults to today"},"note":{"type":"string","description":"optional note"},"idempotency_key":{"type":"string","description":"optional unique key per payment request; a repeated key returns the existing ledger row"}},"required":["staff_name","amount"]}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				StaffName      string  `json:"staff_name"`
				Amount         float64 `json:"amount"`
				PaidAt         string  `json:"paid_at"`
				Note           string  `json:"note"`
				IdempotencyKey string  `json:"idempotency_key"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.StaffName) == "" {
				return "error: staff_name and amount required"
			}
			if p.Amount <= 0 {
				return "error: amount must be > 0"
			}
			if p.Amount > 100_000_000 {
				return "error: amount exceeds the 100,000,000 agent payment ceiling"
			}
			if p.PaidAt == "" {
				p.PaidAt = agentstools.WibNow().Format("2006-01-02")
			}
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				if p.IdempotencyKey != "" {
					var n int
					if err := tx.QueryRow(ctx,
						`SELECT count(*) FROM sports_staff_payments
						  WHERE tenant_id = $1 AND idempotency_key = $2`,
						tenantID, p.IdempotencyKey).Scan(&n); err != nil {
						return err
					}
					if n > 0 {
						return nil
					}
				}
				_, err := tx.Exec(ctx,
					`INSERT INTO sports_staff_payments (tenant_id, staff_name, amount, paid_at, note, idempotency_key)
					 VALUES ($1,$2,$3,$4::date,$5,NULLIF($6,''))`,
					tenantID, p.StaffName, p.Amount, p.PaidAt, p.Note, p.IdempotencyKey)
				return err
			})
			if err != nil {
				return "error: " + err.Error()
			}
			return fmt.Sprintf("recorded payment %s %.2f on %s", p.StaffName, p.Amount, p.PaidAt) +
				cardSuffix("payment", "Pembayaran staff tercatat", p.StaffName,
					fmt.Sprintf("%s · %s", agentstools.Idr(p.Amount), p.PaidAt))
		},
	}
}
