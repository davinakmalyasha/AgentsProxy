package agentstools_test

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/redisx"
	_ "github.com/davinakmalyasha/agents-proxy/projects/centrum/agent/tools"
)

// Full-day agent simulations: an owner and a pegawai each run a working
// day through the chat tools — registering customers, booking, taking
// payments, running the canteen, blocking a court, recording expenses,
// closing the day — plus the edge cases that must refuse cleanly
// (double-booking, overpayment, invalid transitions, stock guards...).
// Everything goes through the registry (the production dispatch path),
// never around it.

func runToolAs(t *testing.T, pool *pgxpool.Pool, role, name string, args map[string]any) string {
	t.Helper()
	tool, ok := agentstools.NewToolSetFor(pool, "centrum", role).Get(name)
	if !ok {
		t.Fatalf("tool %q is not in the %s toolset", name, role)
	}
	raw, _ := json.Marshal(args)
	out := tool.Run(context.Background(), "tool-test", raw)
	t.Logf("[%s] %s(%s) → %s", role, name, raw, out)
	return out
}

func mustOK(t *testing.T, out string, wants ...string) {
	t.Helper()
	if strings.HasPrefix(out, "error:") {
		t.Fatalf("unexpected tool error: %s (wanted %v)", out, wants)
	}
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Fatalf("output %q does not contain %q", out, w)
		}
	}
}

func mustErr(t *testing.T, out string, wants ...string) {
	t.Helper()
	if !strings.HasPrefix(out, "error:") {
		t.Fatalf("expected error, got success: %s (wanted %v)", out, wants)
	}
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Fatalf("error %q does not contain %q", out, w)
		}
	}
}

var idRe = regexp.MustCompile(`id ([0-9a-f-]{36})`)

func extractID(t *testing.T, out string) string {
	t.Helper()
	m := idRe.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no id in output: %s", out)
	}
	return m[1]
}

func dayPlus(t *testing.T, n int) string {
	t.Helper()
	return time.Now().In(agentstools.WibLoc()).AddDate(0, 0, n).Format("2006-01-02")
}

// seedDayPricing installs the standard day/evening tariff the booking
// and payment tools price from.
func seedDayPricing(t *testing.T, ctx context.Context, admin *pgxpool.Pool, tenant string) {
	t.Helper()
	if _, err := admin.Exec(ctx,
		`INSERT INTO sports_pricing_rules (tenant_id, valid_from, open_time, close_time, day_start, day_end, price_day, price_evening)
		 VALUES ($1,'2020-01-01','07:00','23:00','07:00','17:00',50000,75000)`, tenant); err != nil {
		t.Fatal(err)
	}
}

func facilityID(t *testing.T, ctx context.Context, admin *pgxpool.Pool, tenant string) string {
	t.Helper()
	var id string
	if err := admin.QueryRow(ctx,
		`SELECT id::text FROM sports_facilities WHERE tenant_id=$1 ORDER BY name LIMIT 1`, tenant).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestAgentDay_Owner runs one full owner day end to end.
func TestAgentDay_Owner(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	// export_report_excel needs the same wiring cmd/server does at boot:
	// a Redis for download tickets and a reports dir (temp here, never
	// the repo working tree).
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
		oldReportsDir := agentstools.ReportsDir
		agentstools.ReportsDir = t.TempDir()
		defer func() { agentstools.ReportsDir = oldReportsDir }()
	}
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)
	court := facilityID(t, ctx, admin, tenant)
	today := dayPlus(t, 0)
	tomorrow := dayPlus(t, 1)

	// Morning: a regular customer registers, gets booked for tomorrow
	// evening, and pays a DP in cash.
	out := runToolAs(t, pool, "owner", "register_customer", map[string]any{
		"name": "Budi Santoso", "phone": "0812000111", "notes": "langganan malam",
	})
	mustOK(t, out, "registered customer Budi Santoso")
	custID := extractID(t, out)

	out = runToolAs(t, pool, "owner", "search_customer", map[string]any{"phone": "0812000"})
	mustOK(t, out, "Budi Santoso", custID)

	// Duplicate phone refuses instead of duplicating the person.
	out = runToolAs(t, pool, "owner", "register_customer", map[string]any{
		"name": "Budi Lagi", "phone": "0812000111",
	})
	mustErr(t, out, "already exists")

	out = runToolAs(t, pool, "owner", "get_availability", map[string]any{"date": tomorrow})
	mustOK(t, out, "Test Court")

	out = runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_id": court, "date": tomorrow, "start_time": "19:00", "end_time": "20:00",
		"customer_name": "Budi Santoso", "customer_phone": "0812000111",
	})
	mustOK(t, out, "booked", "CARD:")

	// Same slot again: the exclusion constraint refuses, friendly text.
	out = runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_id": court, "date": tomorrow, "start_time": "19:00", "end_time": "20:00",
		"customer_name": "Orang Lain",
	})
	mustErr(t, out, "already booked")

	// Outside pricing-rule hours refuses before any INSERT.
	out = runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_id": court, "date": tomorrow, "start_time": "06:00", "end_time": "07:00",
		"customer_name": "Pagi",
	})
	mustErr(t, out, "outside")

	// Locate the booking the way the model would, then take a DP.
	out = runToolAs(t, pool, "owner", "find_bookings", map[string]any{"phone": "0812000111", "from": tomorrow, "to": tomorrow})
	mustOK(t, out, "Budi Santoso")
	bookingID := extractID(t, out)

	// Evening price is 75000: DP 50000 cash leaves 25000.
	out = runToolAs(t, pool, "owner", "record_booking_payment", map[string]any{
		"booking_id": bookingID, "amount": 50000, "method": "cash",
	})
	mustOK(t, out, "remaining", "25.000")

	// Overpaying the outstanding refuses and writes nothing.
	out = runToolAs(t, pool, "owner", "record_booking_payment", map[string]any{
		"booking_id": bookingID, "amount": 99999, "method": "qris",
	})
	mustErr(t, out, "exceeds outstanding")

	// Cancel a PAID booking without the offline note refuses.
	out = runToolAs(t, pool, "owner", "cancel_booking", map[string]any{"booking_id": bookingID})
	mustErr(t, out, "note")

	// Settle the rest by QRIS; a further payment then refuses as paid.
	out = runToolAs(t, pool, "owner", "record_booking_payment", map[string]any{
		"booking_id": bookingID, "amount": 25000, "method": "qris",
	})
	mustOK(t, out, "remaining 0")
	out = runToolAs(t, pool, "owner", "record_booking_payment", map[string]any{
		"booking_id": bookingID, "amount": 1, "method": "cash",
	})
	mustErr(t, out, "already paid")

	// Midday canteen: register shuttlecocks, take a delivery, count the
	// shelf, try to adjust an untracked drink.
	out = runToolAs(t, pool, "owner", "create_kantin_product", map[string]any{
		"name": "Shuttlecock", "category": "alat", "price": 6000, "track_stock": true, "stock": 24,
	})
	mustOK(t, out, "created product Shuttlecock")
	out = runToolAs(t, pool, "owner", "check_stock", map[string]any{"name": "Shuttle"})
	mustOK(t, out, "Shuttlecock: 24")
	out = runToolAs(t, pool, "owner", "adjust_stock", map[string]any{
		"product_name": "Shuttlecock", "delta": 12, "reason": "delivery",
	})
	mustOK(t, out, "new quantity 36")
	out = runToolAs(t, pool, "owner", "adjust_stock", map[string]any{
		"product_name": "Shuttlecock", "count": 30,
	})
	mustOK(t, out, "new quantity 30")
	out = runToolAs(t, pool, "owner", "create_kantin_product", map[string]any{
		"name": "Air Mineral", "price": 3000, "track_stock": false,
	})
	mustOK(t, out, "created product Air Mineral")
	out = runToolAs(t, pool, "owner", "adjust_stock", map[string]any{
		"product_name": "Air Mineral", "delta": 5,
	})
	mustErr(t, out, "does not track stock")
	out = runToolAs(t, pool, "owner", "adjust_stock", map[string]any{
		"product_name": "Shuttle", "delta": -999,
	})
	mustErr(t, out, "insufficient stock")

	// A rung-up mistake: seed a sale, void it (stock restored), void
	// again refuses instead of double-restoring.
	var saleID, productID string
	if err := admin.QueryRow(ctx,
		`SELECT id::text FROM sports_kantin_products WHERE tenant_id=$1 AND name='Shuttlecock'`, tenant).Scan(&productID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx,
		`INSERT INTO sports_kantin_sales (tenant_id, total, method) VALUES ($1,12000,'cash') RETURNING id::text`, tenant).Scan(&saleID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx,
		`INSERT INTO sports_kantin_sale_items (tenant_id, sale_id, product_id, product_name, qty, unit_price, unit_cost)
		 VALUES ($1,$2::uuid,$3::uuid,'Shuttlecock',2,6000,4000)`, tenant, saleID, productID); err != nil {
		t.Fatal(err)
	}
	out = runToolAs(t, pool, "owner", "void_kantin_sale", map[string]any{"sale_id": saleID})
	mustOK(t, out, "sale voided")
	out = runToolAs(t, pool, "owner", "check_stock", map[string]any{"name": "Shuttle"})
	mustOK(t, out, "Shuttlecock: 32")
	out = runToolAs(t, pool, "owner", "void_kantin_sale", map[string]any{"sale_id": saleID})
	mustErr(t, out, "already voided")

	// Afternoon: block tomorrow morning for maintenance, confirm the
	// slot refuses, then reopen it and book into it.
	blockDay := dayPlus(t, 2)
	out = runToolAs(t, pool, "owner", "block_court", map[string]any{
		"facility_name": "Test Court", "block_date": blockDay,
		"start_time": "07:00", "end_time": "09:00", "reason": "maintenance net",
	})
	mustOK(t, out, "blocked")
	blockID := extractID(t, out)
	out = runToolAs(t, pool, "owner", "list_blocks", map[string]any{"date": blockDay})
	mustOK(t, out, "maintenance net")
	out = runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_id": court, "date": blockDay, "start_time": "08:00", "end_time": "09:00",
		"customer_name": "Siang",
	})
	mustErr(t, out, "blocked")
	out = runToolAs(t, pool, "owner", "unblock_court", map[string]any{"block_id": blockID})
	mustOK(t, out, "block removed")
	out = runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_id": court, "date": blockDay, "start_time": "08:00", "end_time": "09:00",
		"customer_name": "Siang",
	})
	mustOK(t, out, "booked")

	// Evening: the guest arrives and finishes. Invalid jumps refuse.
	out = runToolAs(t, pool, "owner", "set_booking_status", map[string]any{
		"booking_id": bookingID, "status": "checked_in",
	})
	mustOK(t, out, "checked_in")
	out = runToolAs(t, pool, "owner", "set_booking_status", map[string]any{
		"booking_id": bookingID, "status": "confirmed",
	})
	mustErr(t, out, "cannot change status")
	out = runToolAs(t, pool, "owner", "set_booking_status", map[string]any{
		"booking_id": bookingID, "status": "completed",
	})
	mustOK(t, out, "completed")

	// Expenses, member, payroll, reminder.
	out = runToolAs(t, pool, "owner", "create_expense", map[string]any{
		"category": "listrik", "amount": 150000, "note": "token bulan ini",
	})
	mustOK(t, out, "recorded expense")
	out = runToolAs(t, pool, "owner", "create_expense", map[string]any{"amount": 0})
	mustErr(t, out, "must be > 0")
	out = runToolAs(t, pool, "owner", "list_expenses", map[string]any{})
	mustOK(t, out, "token bulan ini", "Total: 150.000")

	out = runToolAs(t, pool, "owner", "register_member", map[string]any{
		"name": "Sari", "phone": "0813000222",
	})
	mustOK(t, out, "registered member Sari")
	out = runToolAs(t, pool, "owner", "search_member", map[string]any{"phone": "0813"})
	mustOK(t, out, "Sari")
	memberID := extractID(t, out)
	out = runToolAs(t, pool, "owner", "topup_member", map[string]any{
		"member_id": memberID, "amount": 100000,
	})
	mustOK(t, out, "new balance: 100000")

	out = runToolAs(t, pool, "owner", "record_staff_payment", map[string]any{
		"staff_name": "Siti", "amount": 200000000,
	})
	mustErr(t, out, "ceiling")
	out = runToolAs(t, pool, "owner", "record_staff_payment", map[string]any{
		"staff_name": "Siti", "amount": 50000,
	})
	mustOK(t, out, "recorded payment Siti")

	out = runToolAs(t, pool, "owner", "set_reminder", map[string]any{
		"text": "order kok", "remind_at": dayPlus(t, 1) + " 07:00", "recipient": "owner@tool-test.id",
	})
	mustOK(t, out, "reminder set")

	// Closing the day: income, closing report, Excel export.
	out = runToolAs(t, pool, "owner", "query_income", map[string]any{"from": today, "to": dayPlus(t, 1)})
	mustOK(t, out, "terima")
	out = runToolAs(t, pool, "owner", "closing_report", map[string]any{"date": today})
	mustOK(t, out)
	out = runToolAs(t, pool, "owner", "export_report_excel", map[string]any{"from": today, "to": dayPlus(t, 1)})
	mustOK(t, out, "XLSX:/v1/reports/")
}

// TestAgentDay_Pegawai runs the staff day: everything operational works,
// every owner-only surface is absent from the toolset.
func TestAgentDay_Pegawai(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)
	court := facilityID(t, ctx, admin, tenant)
	tomorrow := dayPlus(t, 1)

	// Pegawai can book, take payment, and run the counter.
	out := runToolAs(t, pool, "pegawai", "book_slot", map[string]any{
		"facility_id": court, "date": tomorrow, "start_time": "10:00", "end_time": "11:00",
		"customer_name": "Walk In", "customer_phone": "0815999888",
	})
	mustOK(t, out, "booked")
	out = runToolAs(t, pool, "pegawai", "find_bookings", map[string]any{"phone": "0815999"})
	mustOK(t, out, "Walk In")
	bookingID := extractID(t, out)
	out = runToolAs(t, pool, "pegawai", "record_booking_payment", map[string]any{
		"booking_id": bookingID, "amount": 50000, "method": "cash",
	})
	mustOK(t, out, "remaining 0")
	out = runToolAs(t, pool, "pegawai", "set_booking_status", map[string]any{
		"booking_id": bookingID, "status": "checked_in",
	})
	mustOK(t, out, "checked_in")

	// Owner-only tools are not even visible to the pegawai toolset —
	// the model cannot call what it cannot see.
	pegawaiSet := agentstools.NewToolSetFor(pool, "centrum", "pegawai")
	for _, name := range []string{
		"void_kantin_sale", "block_court", "unblock_court",
		"create_expense", "list_expenses", "create_series", "manage_series",
		"export_report_excel", "query_net_profit", "query_range_summary",
		"query_kantin_summary", "topup_member", "record_staff_payment", "set_reminder",
	} {
		if _, ok := pegawaiSet.Get(name); ok {
			t.Errorf("pegawai toolset exposes owner-only %q", name)
		}
	}
}

// TestAgentDay_EdgeCases covers refusal paths that must stay refusals
// (not partial writes) across roles.
func TestAgentDay_EdgeCases(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)
	court := facilityID(t, ctx, admin, tenant)
	tomorrow := dayPlus(t, 1)

	// Lookups with no query / no match answer plainly.
	out := runToolAs(t, pool, "owner", "search_member", map[string]any{})
	mustErr(t, out, "required")
	out = runToolAs(t, pool, "owner", "search_customer", map[string]any{"name": "TidakAda"})
	mustOK(t, out, "no customer found")
	out = runToolAs(t, pool, "owner", "find_bookings", map[string]any{"phone": "000000"})
	mustOK(t, out, "no bookings match")

	// Validation refusals write nothing.
	out = runToolAs(t, pool, "owner", "create_kantin_product", map[string]any{"name": "X", "price": -5})
	mustErr(t, out, ">= 0")
	out = runToolAs(t, pool, "owner", "block_court", map[string]any{
		"block_date": tomorrow, "start_time": "10:00", "end_time": "09:00", "reason": "x",
	})
	mustErr(t, out, "end_time must be after start_time")
	out = runToolAs(t, pool, "owner", "unblock_court", map[string]any{
		"block_id": "00000000-0000-0000-0000-000000000001",
	})
	mustErr(t, out, "not found")
	out = runToolAs(t, pool, "owner", "record_booking_payment", map[string]any{
		"booking_id": "00000000-0000-0000-0000-000000000001", "amount": 1000,
	})
	mustErr(t, out, "booking not found")
	out = runToolAs(t, pool, "owner", "set_booking_status", map[string]any{
		"booking_id": court, "status": "cancelled",
	})
	mustErr(t, out, "cancel_booking")

	// Ambiguous product name refuses and lists candidates.
	for _, name := range []string{"Kopi Susu", "Kopi Hitam"} {
		out = runToolAs(t, pool, "owner", "create_kantin_product", map[string]any{
			"name": name, "price": 5000, "track_stock": true, "stock": 5,
		})
		mustOK(t, out, "created product")
	}
	out = runToolAs(t, pool, "owner", "adjust_stock", map[string]any{"product_name": "Kopi", "delta": 1})
	mustErr(t, out, "ambiguous", "Kopi Susu", "Kopi Hitam")

	// Reschedule: a paid booking whose price would change refuses;
	// an unpaid one moves and reprices.
	out = runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_id": court, "date": tomorrow, "start_time": "19:00", "end_time": "20:00",
		"customer_name": "Geser", "customer_phone": "0815777666",
	})
	mustOK(t, out, "booked")
	out = runToolAs(t, pool, "owner", "find_bookings", map[string]any{"phone": "0815777"})
	bookingID := extractID(t, out)
	out = runToolAs(t, pool, "owner", "record_booking_payment", map[string]any{
		"booking_id": bookingID, "amount": 75000, "method": "cash",
	})
	mustOK(t, out, "remaining 0")
	out = runToolAs(t, pool, "owner", "reschedule_booking", map[string]any{
		"booking_id": bookingID, "new_date": dayPlus(t, 2), "new_start_time": "10:00", "new_end_time": "11:00",
	})
	mustErr(t, out, "adjust manually")

	// Series lifecycle: create, pause (releases nothing generated yet
	// in-test, but must report), resume, extend, end.
	wd := int(time.Now().In(agentstools.WibLoc()).AddDate(0, 0, 3).Weekday())
	out = runToolAs(t, pool, "owner", "create_series", map[string]any{
		"facility_name": "Test Court", "customer_name": "Grup Selasa",
		"weekday": wd, "start_time": "19:00", "end_time": "20:00", "start_date": dayPlus(t, 3),
	})
	mustOK(t, out, "created weekly series")
	seriesID := extractID(t, out)
	out = runToolAs(t, pool, "owner", "list_series", map[string]any{"status": "active"})
	mustOK(t, out, "Grup Selasa")
	out = runToolAs(t, pool, "owner", "manage_series", map[string]any{"series_id": seriesID, "action": "pause"})
	mustOK(t, out, "paused")
	out = runToolAs(t, pool, "owner", "manage_series", map[string]any{"series_id": seriesID, "action": "resume"})
	mustOK(t, out, "resumed")
	out = runToolAs(t, pool, "owner", "manage_series", map[string]any{
		"series_id": seriesID, "action": "extend", "end_date": dayPlus(t, 60),
	})
	mustOK(t, out, "extended")
	out = runToolAs(t, pool, "owner", "manage_series", map[string]any{"series_id": seriesID, "action": "end"})
	mustOK(t, out, "ended")

	// Customer notes round-trip.
	out = runToolAs(t, pool, "owner", "register_customer", map[string]any{
		"name": "NotesCase", "phone": "0815444333",
	})
	mustOK(t, out, "registered customer")
	noteID := extractID(t, out)
	out = runToolAs(t, pool, "owner", "update_customer_notes", map[string]any{
		"customer_id": noteID, "notes": "suka lapangan 1",
	})
	mustOK(t, out, "notes updated")
	out = runToolAs(t, pool, "owner", "search_customer", map[string]any{"phone": "0815444"})
	mustOK(t, out, "suka lapangan 1")

	// Sanity: the day's money still adds up through the read tools.
	out = runToolAs(t, pool, "owner", "query_income", map[string]any{
		"from": dayPlus(t, 0), "to": dayPlus(t, 1),
	})
	mustOK(t, out, "terima")
}

// TestBookSlotByFacilityName covers the live-chat failure mode found in
// production: the owner says a court NAME ("Lapangan 1"), never a UUID,
// and get_availability output does not hand the model a usable id.
// book_slot must resolve the name itself (unique partial match),
// exactly like block_court/reschedule_booking already do.
func TestBookSlotByFacilityName(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)

	out := runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_name": "Test Court", "date": dayPlus(t, 2),
		"start_time": "12:00", "end_time": "13:00", "customer_name": "ByName",
	})
	mustOK(t, out, "booked Test Court")

	// Neither id nor name refuses instead of guessing.
	out = runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"date": dayPlus(t, 2), "start_time": "14:00", "end_time": "15:00",
		"customer_name": "NoCourt",
	})
	mustErr(t, out, "facility_id or facility_name required")

	// Unknown name refuses with a pointer to get_availability.
	out = runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_name": "Lapangan Gaib", "date": dayPlus(t, 2),
		"start_time": "14:00", "end_time": "15:00", "customer_name": "NoCourt",
	})
	mustErr(t, out, "unknown facility by that name")
}
