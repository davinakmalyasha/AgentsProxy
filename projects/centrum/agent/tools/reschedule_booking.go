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
	"github.com/davinakmalyasha/agents-proxy/internal/pgerr"
	"github.com/davinakmalyasha/agents-proxy/projects/centrum/backend/pricing"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() { agentstools.Register("centrum", "reschedule_booking", rescheduleBookingTool) }

// reschedule_booking moves a booking's date/time (and optionally court)
// with the same guards as book_slot: facility hours, pricing-rule hours,
// court blocks, and the overlap exclusion constraint as backstop. Price
// is recomputed from the tenant's rule for the new window — never from
// the model — and a booking with money already taken whose price would
// change is refused (adjust it manually so the ledger stays honest).
func rescheduleBookingTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "reschedule_booking", Mutating: true,
		Description: "Move a booking to a new date/time and optionally another court. " +
			"Price is recomputed from the venue's pricing rule for the new window. " +
			"Find the booking_id with find_bookings first. Cancelled/completed " +
			"bookings cannot be rescheduled.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"booking_id":{"type":"string"},"new_date":{"type":"string","format":"date"},"new_start_time":{"type":"string","description":"HH:MM"},"new_end_time":{"type":"string","description":"HH:MM"},"facility_name":{"type":"string","description":"new court name, e.g. Lapangan Dua"},"facility_id":{"type":"string","description":"new court id when known"}}}`),
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				BookingID    string `json:"booking_id"`
				NewDate      string `json:"new_date"`
				NewStartTime string `json:"new_start_time"`
				NewEndTime   string `json:"new_end_time"`
				FacilityName string `json:"facility_name"`
				FacilityID   string `json:"facility_id"`
			}
			if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.BookingID) == "" {
				return "error: booking_id required"
			}
			if strings.TrimSpace(p.NewDate) == "" && strings.TrimSpace(p.NewStartTime) == "" && strings.TrimSpace(p.NewEndTime) == "" && strings.TrimSpace(p.FacilityName) == "" && strings.TrimSpace(p.FacilityID) == "" {
				return "error: give new_date, new_start_time, new_end_time, or a new facility"
			}
			norm := func(s string) string {
				parts := strings.Split(strings.TrimSpace(s), ":")
				if len(parts) >= 2 {
					return parts[0] + ":" + parts[1]
				}
				return strings.TrimSpace(s)
			}

			var (
				facilityLabel string
				finalDate     string
				finalStart    string
				finalEnd      string
				newPrice      float64
			)
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var curFacilityID, curDate, curStart, curEnd, status string
				var curPrice float64
				if err := tx.QueryRow(ctx,
					`SELECT facility_id::text, date::text, start_time::text, end_time::text, status, price
					   FROM sports_bookings WHERE id=$1::uuid AND tenant_id=$2 AND deleted_at IS NULL FOR UPDATE`,
					p.BookingID, tenantID).Scan(&curFacilityID, &curDate, &curStart, &curEnd, &status, &curPrice); err != nil {
					return err
				}
				if status == "cancelled" || status == "completed" || status == "no_show" {
					return fmt.Errorf("booking is %s and cannot be rescheduled", status)
				}
				finalDate = strings.TrimSpace(p.NewDate)
				if finalDate == "" {
					finalDate = curDate
				}
				date, err := time.Parse("2006-01-02", finalDate)
				if err != nil {
					return errors.New("new_date must be YYYY-MM-DD")
				}
				finalStart = norm(p.NewStartTime)
				if finalStart == "" {
					finalStart = norm(curStart)
				}
				finalEnd = norm(p.NewEndTime)
				if finalEnd == "" {
					finalEnd = norm(curEnd)
				}
				startT, e1 := time.Parse("15:04", finalStart)
				endT, e2 := time.Parse("15:04", finalEnd)
				if e1 != nil || e2 != nil {
					return errors.New("times must be HH:MM")
				}
				if !endT.After(startT) {
					return errors.New("end_time must be after start_time")
				}

				targetFacility := curFacilityID
				if strings.TrimSpace(p.FacilityID) != "" {
					targetFacility = strings.TrimSpace(p.FacilityID)
				} else if strings.TrimSpace(p.FacilityName) != "" {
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
						targetFacility = fid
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

				var openStr, closeStr string
				if err := tx.QueryRow(ctx,
					`SELECT name, open_time::text, close_time::text FROM sports_facilities
					  WHERE id=$1::uuid AND tenant_id=$2 AND status='active' AND deleted_at IS NULL`,
					targetFacility, tenantID).Scan(&facilityLabel, &openStr, &closeStr); err != nil {
					return errors.New("unknown facility")
				}
				openT, _ := time.Parse("15:04", norm(openStr))
				closeT, _ := time.Parse("15:04", norm(closeStr))
				if startT.Before(openT) || endT.After(closeT) {
					return fmt.Errorf("outside facility hours %s-%s", openStr, closeStr)
				}

				rule, price, err := pricing.RuleAndPriceFor(ctx, tx, tenantID, date, startT, endT)
				if err != nil {
					if errors.Is(err, pricing.ErrNoRule) {
						return errors.New("no pricing rule covers that date - ask the owner to set prices first")
					}
					return err
				}
				ruleOpen, _ := time.Parse("15:04", norm(rule.OpenTime))
				ruleClose, _ := time.Parse("15:04", norm(rule.CloseTime))
				if startT.Before(ruleOpen) || endT.After(ruleClose) {
					return fmt.Errorf("outside opening hours %s-%s", rule.OpenTime, rule.CloseTime)
				}
				newPrice = price

				// Money already taken pins the price: changing the window
				// would silently reprice a paid booking.
				var paid float64
				if err := tx.QueryRow(ctx,
					`SELECT COALESCE(SUM(amount),0) FROM sports_payments
					  WHERE booking_id=$1::uuid AND tenant_id=$2 AND deleted_at IS NULL`,
					p.BookingID, tenantID).Scan(&paid); err != nil {
					return err
				}
				if paid > 0 && price != curPrice {
					return fmt.Errorf("booking already has %s recorded; the new window reprices to %s — adjust manually so the ledger stays correct", agentstools.Idr(paid), agentstools.Idr(price))
				}

				var blockReason string
				if err := tx.QueryRow(ctx,
					`SELECT reason FROM sports_court_blocks
					  WHERE tenant_id=$1 AND block_date=$2::date
					    AND (facility_id=$3::uuid OR facility_id IS NULL)
					    AND start_time < $4::time AND end_time > $5::time
					  LIMIT 1`,
					tenantID, finalDate, targetFacility, finalEnd, finalStart).Scan(&blockReason); err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if blockReason != "" {
					return fmt.Errorf("slot is blocked (%s) - pick another time", blockReason)
				}

				_, err = tx.Exec(ctx,
					`UPDATE sports_bookings
					    SET facility_id=$1::uuid, date=$2::date, start_time=$3::time, end_time=$4::time, price=$5, updated_at=now()
					  WHERE id=$6::uuid AND tenant_id=$7`,
					targetFacility, finalDate, finalStart, finalEnd, price, p.BookingID, tenantID)
				return err
			})
			if err != nil {
				if pgerr.IsExclusion(err) {
					if pgerr.Constraint(err) != "" {
						return "error: slot already booked"
					}
					return "error: slot is blocked - pick another time"
				}
				if errors.Is(err, pgx.ErrNoRows) {
					return "error: booking not found"
				}
				return "error: " + err.Error()
			}
			return fmt.Sprintf("rescheduled to %s %s-%s at %s (new price %s)", finalDate, finalStart, finalEnd, facilityLabel, agentstools.Idr(newPrice)) +
				cardSuffix("booking", "Booking dipindahkan", facilityLabel,
					fmt.Sprintf("%s %s-%s · %s", finalDate, finalStart, finalEnd, agentstools.Idr(newPrice)))
		},
	}
}
