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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "update_customer_notes", updateCustomerNotesTool) }

// update_customer_notes replaces a customer's notes (the column is
// NOT NULL DEFAULT '', so an empty notes value clears it — same
// semantics as the Pelanggan PATCH). Identify by id (search_customer)
// or by exact phone.
func updateCustomerNotesTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "update_customer_notes", Mutating: true,
		Description: "Set or clear a customer's notes (preferences, context for " +
			"staff). Identify by customer_id (from search_customer) or phone. " +
			"Empty notes clears the field.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"customer_id":{"type":"string","description":"from search_customer"},"phone":{"type":"string","description":"exact phone when the id is unknown"},"notes":{"type":"string","description":"the new notes text; empty clears"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				CustomerID string `json:"customer_id"`
				Phone      string `json:"phone"`
				Notes      string `json:"notes"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: invalid args: " + err.Error()
			}
			if strings.TrimSpace(p.CustomerID) == "" && strings.TrimSpace(p.Phone) == "" {
				return "error: customer_id or phone required (find them with search_customer)"
			}
			var affected int64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var tag pgconn.CommandTag
				var err error
				if strings.TrimSpace(p.CustomerID) != "" {
					tag, err = tx.Exec(ctx,
						`UPDATE sports_customers SET notes=$1
						  WHERE id=$2::uuid AND tenant_id=$3 AND deleted_at IS NULL`,
						p.Notes, strings.TrimSpace(p.CustomerID), tenantID)
				} else {
					tag, err = tx.Exec(ctx,
						`UPDATE sports_customers SET notes=$1
						  WHERE phone=$2 AND tenant_id=$3 AND deleted_at IS NULL`,
						p.Notes, strings.TrimSpace(p.Phone), tenantID)
				}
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
				return "error: customer not found"
			}
			return fmt.Sprintf("customer notes updated (id %s)", strings.TrimSpace(p.CustomerID)) +
				cardSuffix("customer", "Catatan pelanggan diperbarui", "", "ID: "+strings.TrimSpace(p.CustomerID))
		},
	}
}
