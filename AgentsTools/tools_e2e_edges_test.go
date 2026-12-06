package agentstools_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/redisx"
)

// Second-wave edge coverage from the live-run audit: idempotency
// replays, state-machine refusals, reschedule conflicts, stock-count
// guards, series release accounting, export-token validation, money
// ceilings, and category filtering — the cases a single happy-path
// owner day does not reach.

func TestAgentE2E_IdempotencyReplays(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)
	court := facilityID(t, ctx, admin, tenant)
	day := dayPlus(t, 1)

	bookArgs := map[string]any{
		"facility_id": court, "date": day, "start_time": "19:00", "end_time": "20:00",
		"customer_name": "Idem", "customer_phone": "0812000777", "idempotency_key": "e2e-book-1",
	}
	out := runToolAs(t, pool, "owner", "book_slot", bookArgs)
	mustOK(t, out, "booked")
	// Replay with the same key: original booking returned, no duplicate.
	out = runToolAs(t, pool, "owner", "book_slot", bookArgs)
	mustOK(t, out, "already booked")
	var n int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM sports_bookings WHERE tenant_id=$1 AND idempotency_key='e2e-book-1'`, tenant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("idempotent book created %d rows, want 1", n)
	}

	out = runToolAs(t, pool, "owner", "find_bookings", map[string]any{"phone": "0812000777"})
	bookingID := extractID(t, out)
	payArgs := map[string]any{
		"booking_id": bookingID, "amount": 20000, "method": "cash", "idempotency_key": "e2e-pay-1",
	}
	out = runToolAs(t, pool, "owner", "record_booking_payment", payArgs)
	mustOK(t, out, "remaining")
	out = runToolAs(t, pool, "owner", "record_booking_payment", payArgs)
	mustOK(t, out, "already recorded")
	if err := admin.QueryRow(ctx, `SELECT COALESCE(SUM(amount),0) FROM sports_payments WHERE tenant_id=$1 AND booking_id=$2::uuid`, tenant, bookingID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 20000 {
		t.Fatalf("idempotent payment summed %d, want 20000 (no double charge)", n)
	}

	out = runToolAs(t, pool, "owner", "register_member", map[string]any{"name": "IdemMember", "phone": "0812000333"})
	memberID := extractID(t, out)
	topupArgs := map[string]any{"member_id": memberID, "amount": 50000, "idempotency_key": "e2e-topup-1"}
	out = runToolAs(t, pool, "owner", "topup_member", topupArgs)
	mustOK(t, out, "new balance: 50000")
	out = runToolAs(t, pool, "owner", "topup_member", topupArgs)
	mustOK(t, out, "already recorded")
	var bal float64
	if err := admin.QueryRow(ctx, `SELECT balance FROM sports_members WHERE id=$1::uuid`, memberID).Scan(&bal); err != nil {
		t.Fatal(err)
	}
	if bal != 50000 {
		t.Fatalf("balance=%v want 50000 (replay must not double-credit)", bal)
	}
}

func TestAgentE2E_StatusMachineEdges(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)
	court := facilityID(t, ctx, admin, tenant)
	day := dayPlus(t, 1)

	// pending -> checked_in is not a legal jump (must confirm first).
	var pendingID string
	if err := admin.QueryRow(ctx,
		`INSERT INTO sports_bookings (tenant_id, facility_id, date, start_time, end_time, customer_name, customer_phone, status, price)
		 SELECT $1, id, $2::date, '10:00', '11:00', 'PendingCase', '0812000555', 'pending', 50000
		   FROM sports_facilities WHERE tenant_id=$1 LIMIT 1 RETURNING id::text`,
		tenant, day).Scan(&pendingID); err != nil {
		t.Fatal(err)
	}
	out := runToolAs(t, pool, "owner", "set_booking_status", map[string]any{
		"booking_id": pendingID, "status": "checked_in",
	})
	mustErr(t, out, "cannot change status from pending to checked_in")

	// confirmed -> completed skips checked_in: refused. Register the
	// customer first so the no-show bump below has a directory row.
	out = runToolAs(t, pool, "owner", "register_customer", map[string]any{
		"name": "NoShowCase", "phone": "0812000666",
	})
	mustOK(t, out, "registered customer")
	out = runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_id": court, "date": day, "start_time": "19:00", "end_time": "20:00",
		"customer_name": "NoShowCase", "customer_phone": "0812000666",
	})
	mustOK(t, out, "booked")
	out = runToolAs(t, pool, "owner", "find_bookings", map[string]any{"phone": "0812000666"})
	bookingID := extractID(t, out)
	out = runToolAs(t, pool, "owner", "set_booking_status", map[string]any{
		"booking_id": bookingID, "status": "completed",
	})
	mustErr(t, out, "cannot change status from confirmed to completed")

	// confirmed -> no_show bumps the customer's no-show counter once.
	out = runToolAs(t, pool, "owner", "set_booking_status", map[string]any{
		"booking_id": bookingID, "status": "no_show",
	})
	mustOK(t, out, "no_show")
	var noShow int
	if err := admin.QueryRow(ctx,
		`SELECT no_show_count FROM sports_customers WHERE tenant_id=$1 AND phone LIKE '%812000666'`, tenant).Scan(&noShow); err != nil {
		t.Fatal(err)
	}
	if noShow != 1 {
		t.Fatalf("no_show_count=%d want 1", noShow)
	}
}

func TestAgentE2E_RescheduleEdges(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)
	court := facilityID(t, ctx, admin, tenant)
	day := dayPlus(t, 1)

	book := func(start, end, name, phone string) string {
		out := runToolAs(t, pool, "owner", "book_slot", map[string]any{
			"facility_id": court, "date": day, "start_time": start, "end_time": end,
			"customer_name": name, "customer_phone": phone,
		})
		mustOK(t, out, "booked")
		out = runToolAs(t, pool, "owner", "find_bookings", map[string]any{"phone": phone})
		return extractID(t, out)
	}
	aID := book("10:00", "11:00", "ReschedA", "0812000110")
	book("12:00", "13:00", "ReschedB", "0812000111")

	// Into an occupied slot: exclusion constraint refuses.
	out := runToolAs(t, pool, "owner", "reschedule_booking", map[string]any{
		"booking_id": aID, "new_start_time": "12:00", "new_end_time": "13:00",
	})
	mustErr(t, out, "already booked")

	// Into a blocked window: the block reason surfaces.
	out = runToolAs(t, pool, "owner", "block_court", map[string]any{
		"facility_id": court, "block_date": day, "start_time": "14:00", "end_time": "16:00", "reason": "service ac",
	})
	mustOK(t, out, "blocked")
	out = runToolAs(t, pool, "owner", "reschedule_booking", map[string]any{
		"booking_id": aID, "new_start_time": "14:00", "new_end_time": "15:00",
	})
	mustErr(t, out, "blocked", "service ac")

	// Into a free slot at the same price: moves.
	out = runToolAs(t, pool, "owner", "reschedule_booking", map[string]any{
		"booking_id": aID, "new_start_time": "11:00", "new_end_time": "12:00",
	})
	mustOK(t, out, "rescheduled")

	// Unknown booking refuses.
	out = runToolAs(t, pool, "owner", "reschedule_booking", map[string]any{
		"booking_id": "00000000-0000-0000-0000-000000000001", "new_start_time": "16:00", "new_end_time": "17:00",
	})
	mustErr(t, out, "booking not found")
}

func TestAgentE2E_StockEdges(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"

	out := runToolAs(t, pool, "owner", "create_kantin_product", map[string]any{
		"name": "Aqua Gelas", "price": 2000, "track_stock": false,
	})
	mustOK(t, out, "created product")
	// Physical count on an untracked product refuses (invents units).
	out = runToolAs(t, pool, "owner", "adjust_stock", map[string]any{
		"product_name": "Aqua Gelas", "count": 10,
	})
	mustErr(t, out, "does not track stock")
	// Negative count refuses before touching the DB.
	out = runToolAs(t, pool, "owner", "adjust_stock", map[string]any{
		"product_name": "Aqua Gelas", "count": -1,
	})
	mustErr(t, out, "count must be >= 0")

	// low_only surfaces only at/below threshold tracked items.
	out = runToolAs(t, pool, "owner", "create_kantin_product", map[string]any{
		"name": "Kaos Kaki", "price": 8000, "track_stock": true, "stock": 2, "low_stock_threshold": 5,
	})
	mustOK(t, out, "created product")
	out = runToolAs(t, pool, "owner", "check_stock", map[string]any{"low_only": true})
	mustOK(t, out, "Kaos Kaki")
	if strings.Contains(out, "Aqua") {
		t.Fatalf("low_only listed an untracked product: %s", out)
	}
	// Adjust by id (the resolved-identity path) still works.
	var pid string
	if err := admin.QueryRow(ctx, `SELECT id::text FROM sports_kantin_products WHERE tenant_id=$1 AND name='Kaos Kaki'`, tenant).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	out = runToolAs(t, pool, "owner", "adjust_stock", map[string]any{"product_id": pid, "delta": 10})
	mustOK(t, out, "new quantity 12")
	out = runToolAs(t, pool, "owner", "check_stock", map[string]any{"low_only": true})
	mustOK(t, out, "no low-stock items")
}

func TestAgentE2E_SeriesReleaseAccounting(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)
	court := facilityID(t, ctx, admin, tenant)

	wd := int(dayPlusWeekday(t, 7))
	out := runToolAs(t, pool, "owner", "create_series", map[string]any{
		"facility_id": court, "customer_name": "Grup Rilis", "weekday": wd,
		"start_time": "19:00", "end_time": "20:00", "start_date": dayPlus(t, 7),
	})
	mustOK(t, out, "created weekly series")
	seriesID := extractID(t, out)

	seed := func(date string, status string) {
		if _, err := admin.Exec(ctx,
			`INSERT INTO sports_bookings (tenant_id, facility_id, date, start_time, end_time, customer_name, status, price, recurring_series_id)
			 VALUES ($1,$2::uuid,$3::date,'19:00','20:00','Grup Rilis',$4,75000,$5::uuid)`,
			tenant, court, date, status, seriesID); err != nil {
			t.Fatal(err)
		}
	}
	seed(dayPlus(t, 7), "confirmed")
	seed(dayPlus(t, 14), "pending")
	seed(dayPlus(t, -1), "completed") // history: must NOT be released

	out = runToolAs(t, pool, "owner", "manage_series", map[string]any{"series_id": seriesID, "action": "pause"})
	mustOK(t, out, "paused", "released 2")

	var cancelled, completed int
	if err := admin.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE status='cancelled'), count(*) FILTER (WHERE status='completed')
		   FROM sports_bookings WHERE tenant_id=$1 AND recurring_series_id=$2::uuid`,
		tenant, seriesID).Scan(&cancelled, &completed); err != nil {
		t.Fatal(err)
	}
	if cancelled != 2 || completed != 1 {
		t.Fatalf("after pause: cancelled=%d completed=%d, want 2/1 (history untouched)", cancelled, completed)
	}
}

func dayPlusWeekday(t *testing.T, n int) int {
	t.Helper()
	// Weekday of dayPlus(n) in WIB (0=Sunday), computed the same way the
	// series tool interprets the weekday parameter.
	d, err := time.Parse("2006-01-02", dayPlus(t, n))
	if err != nil {
		t.Fatal(err)
	}
	return int(d.Weekday())
}

func TestAgentE2E_MoneyEdges(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)
	court := facilityID(t, ctx, admin, tenant)

	out := runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_id": court, "date": dayPlus(t, 1), "start_time": "10:00", "end_time": "11:00",
		"customer_name": "MoneyEdge", "customer_phone": "0812000222",
	})
	mustOK(t, out, "booked")
	out = runToolAs(t, pool, "owner", "find_bookings", map[string]any{"phone": "0812000222"})
	bookingID := extractID(t, out)

	out = runToolAs(t, pool, "owner", "record_booking_payment", map[string]any{
		"booking_id": bookingID, "amount": 1000, "method": "bitcoin",
	})
	mustErr(t, out, "method must be cash or qris")
	out = runToolAs(t, pool, "owner", "record_booking_payment", map[string]any{
		"booking_id": bookingID, "amount": 0,
	})
	mustErr(t, out, "must be > 0")

	out = runToolAs(t, pool, "owner", "topup_member", map[string]any{
		"member_id": "00000000-0000-0000-0000-000000000001", "amount": 20000000,
	})
	mustErr(t, out, "ceiling")
	out = runToolAs(t, pool, "owner", "create_expense", map[string]any{"amount": 200000000})
	mustErr(t, out, "ceiling")

	// Category filter really filters.
	out = runToolAs(t, pool, "owner", "create_expense", map[string]any{
		"category": "listrik", "amount": 10000, "note": "token-saja",
	})
	mustOK(t, out, "recorded expense")
	out = runToolAs(t, pool, "owner", "create_expense", map[string]any{
		"category": "operasional", "amount": 20000, "note": "galon-saja",
	})
	mustOK(t, out, "recorded expense")
	out = runToolAs(t, pool, "owner", "list_expenses", map[string]any{"category": "listrik"})
	mustOK(t, out, "token-saja")
	if strings.Contains(out, "galon-saja") {
		t.Fatalf("category filter leaked other rows: %s", out)
	}
}

func TestAgentE2E_ExportTokenResolves(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)

	if rurl := os.Getenv("TEST_REDIS_URL"); rurl != "" {
		rdb, err := redisx.NewClient(ctx, rurl)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			agentstools.ReportRDB = nil
			_ = rdb.Close()
		}()
		agentstools.ReportRDB = rdb
		oldDir := agentstools.ReportsDir
		agentstools.ReportsDir = t.TempDir()
		defer func() { agentstools.ReportsDir = oldDir }()

		out := runToolAs(t, pool, "owner", "export_report_excel", map[string]any{
			"from": dayPlus(t, 0), "to": dayPlus(t, 1),
		})
		m := regexp.MustCompile(`XLSX:/v1/reports/([0-9a-f]{64})\.xlsx`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("export marker missing/malformed: %s", out)
		}
		// The token must resolve in Redis (the download path's hot ticket),
		// not just look right in prose.
		if _, err := rdb.Get(ctx, "rpt:"+m[1]).Result(); err != nil {
			t.Fatalf("report token not in Redis: %v", err)
		}
	}
}
