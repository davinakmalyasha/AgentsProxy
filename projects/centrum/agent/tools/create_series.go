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
	"strings"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "create_series", createSeriesTool) }

// create_series mirrors the series create endpoint (owner-only there and
// here): one row; the weekly bookings it generates are produced by the
// same scheduler path as dashboard-created series. Facility may be named
// in words instead of by id.
func createSeriesTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "create_series", Mutating: true,
		Description: "Create a recurring weekly booking series (subscription). Owner " +
			"only. weekday: 0=Sunday..6=Saturday. Resolve the court by name " +
			"(facility_name) or id; get_availability lists courts.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"facility_name":{"type":"string","description":"court name, e.g. Lapangan Satu"},"facility_id":{"type":"string","description":"court id when known"},"customer_name":{"type":"string"},"customer_phone":{"type":"string"},"weekday":{"type":"integer","description":"0=Sunday..6=Saturday"},"start_time":{"type":"string","description":"HH:MM"},"end_time":{"type":"string","description":"HH:MM"},"start_date":{"type":"string","format":"date"},"end_date":{"type":"string","format":"date","description":"optional last date"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				FacilityName  string `json:"facility_name"`
				FacilityID    string `json:"facility_id"`
				CustomerName  string `json:"customer_name"`
				CustomerPhone string `json:"customer_phone"`
				Weekday       *int   `json:"weekday"`
				StartTime     string `json:"start_time"`
				EndTime       string `json:"end_time"`
				StartDate     string `json:"start_date"`
				EndDate       string `json:"end_date"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: invalid args: " + err.Error()
			}
			if strings.TrimSpace(p.CustomerName) == "" {
				return "error: customer_name required"
			}
			if p.Weekday == nil || *p.Weekday < 0 || *p.Weekday > 6 {
				return "error: weekday must be 0-6 (0=Sunday)"
			}
			if strings.TrimSpace(p.StartTime) == "" || strings.TrimSpace(p.EndTime) == "" || p.StartTime >= p.EndTime {
				return "error: start_time must be before end_time (HH:MM)"
			}
			if strings.TrimSpace(p.StartDate) == "" {
				return "error: start_date required (YYYY-MM-DD)"
			}
			facilityID := strings.TrimSpace(p.FacilityID)
			if facilityID == "" && strings.TrimSpace(p.FacilityName) == "" {
				return "error: facility_name or facility_id required"
			}
			var id string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				if facilityID == "" {
					rows, err := tx.Query(ctx,
						`SELECT id::text, name FROM sports_facilities
						  WHERE tenant_id=$1 AND deleted_at IS NULL AND status='active' AND name ILIKE $2
						  ORDER BY name LIMIT 6`,
						tenantID, "%"+strings.TrimSpace(p.FacilityName)+"%")
					if err != nil {
						return err
					}
					defer rows.Close()
					var candidates []string
					for rows.Next() {
						var fid, name string
						if err := rows.Scan(&fid, &name); err != nil {
							return err
						}
						candidates = append(candidates, name)
						facilityID = fid
					}
					if err := rows.Err(); err != nil {
						return err
					}
					if len(candidates) == 0 {
						return errors.New("facility not found by that name")
					}
					if len(candidates) > 1 {
						return fmt.Errorf("ambiguous facility name, matches: %s — ask which one", strings.Join(candidates, ", "))
					}
				} else {
					var one int
					if err := tx.QueryRow(ctx,
						`SELECT 1 FROM sports_facilities WHERE id=$1::uuid AND tenant_id=$2 AND deleted_at IS NULL`,
						facilityID, tenantID).Scan(&one); err != nil {
						return errors.New("facility not found")
					}
				}
				return tx.QueryRow(ctx,
					`INSERT INTO sports_recurring_series (tenant_id, facility_id, customer_name, customer_phone, weekday, start_time, end_time, start_date, end_date, status)
					 VALUES ($1,$2::uuid,$3,$4,$5,$6::time,$7::time,$8::date,NULLIF($9,'')::date,'active') RETURNING id::text`,
					tenantID, facilityID, strings.TrimSpace(p.CustomerName), p.CustomerPhone, *p.Weekday,
					p.StartTime, p.EndTime, p.StartDate, strings.TrimSpace(p.EndDate)).Scan(&id)
			})
			if err != nil {
				return "error: " + err.Error()
			}
			return fmt.Sprintf("created weekly series for %s (id %s)", strings.TrimSpace(p.CustomerName), id) +
				cardSuffix("series", "Member rutin dibuat", strings.TrimSpace(p.CustomerName),
					fmt.Sprintf("%s-%s · mulai %s", strings.TrimSpace(p.StartTime), strings.TrimSpace(p.EndTime), strings.TrimSpace(p.StartDate)))
		},
	}
}
