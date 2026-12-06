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
	"github.com/davinakmalyasha/agents-proxy/internal/pgerr"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "register_customer", registerCustomerTool) }

// register_customer mirrors the customers create endpoint, including
// the unique-phone conflict (reported as "already exists — search them
// with search_customer" so the model continues from the existing row
// instead of duplicating the person).
func registerCustomerTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "register_customer", Mutating: true,
		Description: "Add a customer to the directory (name + phone required, notes " +
			"optional). Check search_customer first; a duplicate phone is " +
			"refused. Walk-in bookings already attach customers by phone, so " +
			"this is mainly for pre-registering someone new.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"},"phone":{"type":"string"},"notes":{"type":"string","description":"optional note, e.g. prefers court 1"}},"required":["name","phone"]}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Name  string `json:"name"`
				Phone string `json:"phone"`
				Notes string `json:"notes"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: invalid args: " + err.Error()
			}
			if strings.TrimSpace(p.Name) == "" {
				return "error: name required"
			}
			if strings.TrimSpace(p.Phone) == "" {
				return "error: phone required"
			}
			var id string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx,
					`INSERT INTO sports_customers (tenant_id, name, phone, notes)
					 VALUES ($1,$2,$3,$4) RETURNING id::text`,
					tenantID, strings.TrimSpace(p.Name), strings.TrimSpace(p.Phone), p.Notes).Scan(&id)
			})
			if err != nil {
				if pgerr.IsUniqueViolation(err) {
					return "error: a customer with that phone already exists — find them with search_customer"
				}
				return "error: " + err.Error()
			}
			return fmt.Sprintf("registered customer %s (id %s)", strings.TrimSpace(p.Name), id) +
				cardSuffix("customer", "Pelanggan terdaftar", strings.TrimSpace(p.Name), "Phone: "+strings.TrimSpace(p.Phone))
		},
	}
}
