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
	"time"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "manage_series", manageSeriesTool) }

// manage_series mirrors the series PATCH semantics: pausing/ending a
// subscription releases its future pending/confirmed bookings in the
// same transaction (WIB today), and reports how many were released.
// Extending only moves end_date — weekly generation picks it up from
// the row, exactly like the dashboard's extend.
func manageSeriesTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "manage_series", Mutating: true,
		Description: "Pause, resume, end or extend a recurring series. Owner only. " +
			"pause/end release future bookings (reported back). extend requires " +
			"end_date (YYYY-MM-DD). Find the id with list_series first.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"series_id":{"type":"string","description":"the series id, from list_series"},"action":{"type":"string","description":"pause|resume|end|extend"},"end_date":{"type":"string","format":"date","description":"required for extend"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				SeriesID string `json:"series_id"`
				Action   string `json:"action"`
				EndDate  string `json:"end_date"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.SeriesID) == "" {
				return "error: series_id and action required"
			}
			action := strings.TrimSpace(p.Action)
			var status string
			switch action {
			case "pause":
				status = "paused"
			case "resume":
				status = "active"
			case "end":
				status = "ended"
			case "extend":
				status = ""
				if strings.TrimSpace(p.EndDate) == "" {
					return "error: end_date required for extend (YYYY-MM-DD)"
				}
				if _, err := time.Parse("2006-01-02", strings.TrimSpace(p.EndDate)); err != nil {
					return "error: end_date must be YYYY-MM-DD"
				}
			default:
				return "error: action must be pause, resume, end or extend"
			}
			var affected, released int64
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var tag pgconn.CommandTag
				var err error
				if action == "extend" {
					tag, err = tx.Exec(ctx,
						`UPDATE sports_recurring_series SET end_date=$1::date
						  WHERE id=$2::uuid AND tenant_id=$3 AND deleted_at IS NULL`,
						strings.TrimSpace(p.EndDate), p.SeriesID, tenantID)
				} else {
					tag, err = tx.Exec(ctx,
						`UPDATE sports_recurring_series SET status=$1
						  WHERE id=$2::uuid AND tenant_id=$3 AND deleted_at IS NULL`,
						status, p.SeriesID, tenantID)
				}
				if err != nil {
					return err
				}
				affected = tag.RowsAffected()
				if affected == 0 {
					return nil
				}
				if status == "paused" || status == "ended" {
					today := agentstools.WibNow().Format("2006-01-02")
					rtag, err := tx.Exec(ctx,
						`UPDATE sports_bookings
						    SET status='cancelled', updated_at=now()
						  WHERE tenant_id=$1
						    AND recurring_series_id=$2::uuid
						    AND date >= $3::date
						    AND status IN ('pending','confirmed')`,
						tenantID, p.SeriesID, today)
					if err != nil {
						return err
					}
					released = rtag.RowsAffected()
				}
				return nil
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return "error: series not found"
				}
				return "error: " + err.Error()
			}
			if affected == 0 {
				return "error: series not found"
			}
			switch action {
			case "extend":
				return fmt.Sprintf("series extended until %s (id %s)", strings.TrimSpace(p.EndDate), p.SeriesID) +
					cardSuffix("series", "Member rutin diperpanjang", "", "Berlaku sampai "+strings.TrimSpace(p.EndDate))
			case "resume":
				return fmt.Sprintf("series resumed (id %s)", p.SeriesID) +
					cardSuffix("series", "Member rutin diaktifkan lagi", "", "ID: "+p.SeriesID)
			default:
				return fmt.Sprintf("series %s; released %d future bookings (id %s)", status, released, p.SeriesID) +
					cardSuffix("series", "Member rutin "+status, "", fmt.Sprintf("%d booking mendatang dilepas", released))
			}
		},
	}
}
