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

func init() { agentstools.Register("centrum", "block_court", blockCourtTool) }

// block_court mirrors the courtblocks create endpoint, including the
// defaults (whole day 07:00-23:00) and facility validation. A facility
// may be named in words instead of by id — resolved like adjust_stock.
func blockCourtTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "block_court", Mutating: true,
		Description: "Block a court (or all courts) for maintenance/a private event on " +
			"a date and hours. Owner only. Omit facility to block every court. " +
			"Blocked slots refuse new bookings with the reason given.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"facility_name":{"type":"string","description":"court name, e.g. Lapangan Satu; omit to block all courts"},"facility_id":{"type":"string","description":"court id when known, from get_availability"},"block_date":{"type":"string","format":"date"},"start_time":{"type":"string","description":"HH:MM, defaults to 07:00"},"end_time":{"type":"string","description":"HH:MM, defaults to 23:00"},"reason":{"type":"string","description":"why the court is blocked"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				FacilityName string `json:"facility_name"`
				FacilityID   string `json:"facility_id"`
				BlockDate    string `json:"block_date"`
				StartTime    string `json:"start_time"`
				EndTime      string `json:"end_time"`
				Reason       string `json:"reason"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "error: invalid args: " + err.Error()
			}
			if strings.TrimSpace(p.BlockDate) == "" {
				return "error: block_date required (YYYY-MM-DD)"
			}
			start := strings.TrimSpace(p.StartTime)
			if start == "" {
				start = "07:00"
			}
			end := strings.TrimSpace(p.EndTime)
			if end == "" {
				end = "23:00"
			}
			if end <= start {
				return "error: end_time must be after start_time"
			}
			facilityID := strings.TrimSpace(p.FacilityID)
			var id string
			var facilityLabel string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				if facilityID == "" && strings.TrimSpace(p.FacilityName) != "" {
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
						facilityLabel = name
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
				}
				if facilityID != "" {
					var name string
					if err := tx.QueryRow(ctx,
						`SELECT name FROM sports_facilities WHERE id=$1::uuid AND tenant_id=$2 AND deleted_at IS NULL`,
						facilityID, tenantID).Scan(&name); err != nil {
						return errors.New("facility not found")
					}
					facilityLabel = name
				}
				if facilityLabel == "" {
					facilityLabel = "Semua lapangan"
				}
				return tx.QueryRow(ctx,
					`INSERT INTO sports_court_blocks (tenant_id, facility_id, block_date, start_time, end_time, reason)
					 VALUES ($1, NULLIF($2,'')::uuid, $3::date, $4::time, $5::time, $6) RETURNING id::text`,
					tenantID, facilityID, p.BlockDate, start, end, strings.TrimSpace(p.Reason)).Scan(&id)
			})
			if err != nil {
				return "error: " + err.Error()
			}
			return fmt.Sprintf("blocked %s on %s %s-%s: %s (id %s)", facilityLabel, p.BlockDate, start, end, strings.TrimSpace(p.Reason), id) +
				cardSuffix("block", "Lapangan diblokir", facilityLabel,
					fmt.Sprintf("%s %s-%s", p.BlockDate, start, end),
					strings.TrimSpace(p.Reason))
		},
	}
}
