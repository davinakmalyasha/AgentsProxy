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

func init() { agentstools.Register("centrum", "search_customer", searchCustomerTool) }

// search_customer resolves a person to their directory row (id, visits,
// no-show history, notes) — the lookup behind find_bookings, register
// flows, and "has this customer booked before?" questions.
func searchCustomerTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "search_customer",
		Description: "Find customers by name or phone (partial matches). Returns id, " +
			"name, phone, visit count, no-show count and notes.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"customer name, may be partial"},"phone":{"type":"string","description":"phone fragment"}}}`),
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
				sql := `SELECT c.id::text, c.name, c.phone, c.notes, c.no_show_count,
				               (SELECT count(*) FROM sports_bookings b
				                 WHERE b.tenant_id=c.tenant_id
				                   AND (b.customer_id = c.id OR b.customer_phone = c.phone)
				                   AND b.status NOT IN ('cancelled')) AS visits
						  FROM sports_customers c
						 WHERE c.tenant_id=$1 AND c.deleted_at IS NULL`
				qargs := []any{tenantID}
				if p.Name != "" {
					qargs = append(qargs, "%"+p.Name+"%")
					sql += fmt.Sprintf(" AND c.name ILIKE $%d", len(qargs))
				}
				if core := phoneCore(p.Phone); core != "" {
					qargs = append(qargs, core)
					sql += fmt.Sprintf(" AND "+phoneDigitsSQL, "c.phone", fmt.Sprintf("$%d", len(qargs)))
				}
				sql += " ORDER BY visits DESC LIMIT 10"
				r, err := tx.Query(ctx, sql, qargs...)
				if err != nil {
					return err
				}
				defer r.Close()
				for r.Next() {
					var id, name, phone, notes string
					var noShow, visits int
					if err := r.Scan(&id, &name, &phone, &notes, &noShow, &visits); err != nil {
						return err
					}
					line := fmt.Sprintf("%s (id %s, phone %s): %d visits, %d no-show", name, id, phone, visits, noShow)
					if strings.TrimSpace(notes) != "" {
						line += "; notes: " + notes
					}
					rows = append(rows, line)
				}
				return r.Err()
			})
			if err != nil {
				return "error: " + err.Error()
			}
			if len(rows) == 0 {
				return "no customer found with that name/phone"
			}
			return strings.Join(rows, "\n")
		},
	}
}
