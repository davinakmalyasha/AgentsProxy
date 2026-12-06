package agentstools_test

import (
	"strings"
	"testing"
)

// Parity wave: the daily-ops surfaces the dashboard already had
// (POS sale, product edit/delete, payment ledger list/edit/delete, expense
// edit/delete, block edit) driven through chat tools, with the same
// backend guards the HTTP handlers enforce.

func TestAgentParity_KantinSale(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"

	out := runToolAs(t, pool, "pegawai", "create_kantin_product", map[string]any{
		"name": "Kok SD", "price": 6000, "track_stock": true, "stock": 10,
	})
	mustOK(t, out, "created product")
	out = runToolAs(t, pool, "pegawai", "create_kantin_product", map[string]any{
		"name": "Teh Botol", "price": 3000, "track_stock": false,
	})
	mustOK(t, out, "created product")

	// Mixed basket by name + id-less lines: 3× tracked + 3× untracked.
	out = runToolAs(t, pool, "pegawai", "record_kantin_sale", map[string]any{
		"method": "qris", "idempotency_key": "sale-1",
		"items": []map[string]any{
			{"product_name": "Kok SD", "qty": 2},
			{"product_name": "Kok SD", "qty": 1},
			{"product_name": "Teh Botol", "qty": 3},
		},
	})
	mustOK(t, out, "recorded kantin sale", "27.000")
	saleID := extractID(t, out)

	// Tracked stock decremented once (aggregated), untracked untouched.
	out = runToolAs(t, pool, "pegawai", "check_stock", map[string]any{"name": "Kok SD"})
	mustOK(t, out, "Kok SD: 7")
	var movements int
	if err := admin.QueryRow(ctx,
		`SELECT count(*) FROM sports_kantin_stock_movements WHERE tenant_id=$1 AND reason='sale'`, tenant).Scan(&movements); err != nil {
		t.Fatal(err)
	}
	if movements != 1 {
		t.Fatalf("sale movements=%d want 1 aggregated row", movements)
	}

	// Idempotent replay: same sale, no second stock decrement.
	out = runToolAs(t, pool, "pegawai", "record_kantin_sale", map[string]any{
		"method": "qris", "idempotency_key": "sale-1",
		"items": []map[string]any{{"product_name": "Kok SD", "qty": 2}},
	})
	mustOK(t, out, "already recorded", saleID)

	// Overselling tracked stock refuses the whole ticket.
	out = runToolAs(t, pool, "pegawai", "record_kantin_sale", map[string]any{
		"items": []map[string]any{{"product_name": "Kok SD", "qty": 99}},
	})
	mustErr(t, out, "out of stock")
	var sales int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM sports_kantin_sales WHERE tenant_id=$1`, tenant).Scan(&sales); err != nil {
		t.Fatal(err)
	}
	if sales != 1 {
		t.Fatalf("sales=%d want 1 (refused sale wrote nothing)", sales)
	}
}

func TestAgentParity_ProductEditDelete(t *testing.T) {
	_, pool, _ := toolTestPool(t)
	out := runToolAs(t, pool, "pegawai", "create_kantin_product", map[string]any{
		"name": "Grip Tape", "price": 5000, "track_stock": true, "stock": 4,
	})
	mustOK(t, out, "created product")

	out = runToolAs(t, pool, "pegawai", "update_kantin_product", map[string]any{
		"product_name": "Grip Tape", "price": 9000,
	})
	mustOK(t, out, "product updated")
	out = runToolAs(t, pool, "pegawai", "check_stock", map[string]any{"name": "Grip"})
	mustOK(t, out, "9.000")

	out = runToolAs(t, pool, "owner", "delete_kantin_product", map[string]any{"product_name": "Grip Tape"})
	mustOK(t, out, "deactivated")
	out = runToolAs(t, pool, "owner", "check_stock", map[string]any{"name": "Grip"})
	mustOK(t, out, "no kantin products found")
	out = runToolAs(t, pool, "owner", "delete_kantin_product", map[string]any{"product_name": "Grip Tape"})
	mustErr(t, out, "not found")
}

func TestAgentParity_PaymentListEditDelete(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)
	court := facilityID(t, ctx, admin, tenant)

	out := runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_id": court, "date": dayPlus(t, 1), "start_time": "10:00", "end_time": "11:00",
		"customer_name": "PayCase", "customer_phone": "0812000444",
	})
	mustOK(t, out, "booked")
	out = runToolAs(t, pool, "owner", "find_bookings", map[string]any{"phone": "0812000444"})
	bookingID := extractID(t, out)
	out = runToolAs(t, pool, "owner", "record_booking_payment", map[string]any{
		"booking_id": bookingID, "amount": 50000, "method": "cash",
	})
	mustOK(t, out, "remaining 0")

	out = runToolAs(t, pool, "owner", "list_booking_payments", map[string]any{"booking_id": bookingID})
	mustOK(t, out, "50.000")
	paymentID := extractID(t, out)

	// Edit: correct the amount down + method + note; status drops to partial.
	out = runToolAs(t, pool, "owner", "update_payment", map[string]any{
		"payment_id": paymentID, "amount": 40000, "method": "qris", "note": "koreksi metode",
	})
	mustOK(t, out, "payment updated")
	out = runToolAs(t, pool, "owner", "list_booking_payments", map[string]any{"booking_id": bookingID})
	mustOK(t, out, "40.000", "qris", "koreksi metode")
	out = runToolAs(t, pool, "owner", "find_bookings", map[string]any{"phone": "0812000444"})
	mustOK(t, out, "/partial")

	// Edit above the booking's value refuses and changes nothing.
	out = runToolAs(t, pool, "owner", "update_payment", map[string]any{
		"payment_id": paymentID, "amount": 60000,
	})
	mustErr(t, out, "exceeds outstanding")
	out = runToolAs(t, pool, "owner", "list_booking_payments", map[string]any{"booking_id": bookingID})
	mustOK(t, out, "40.000")

	out = runToolAs(t, pool, "owner", "delete_payment", map[string]any{"payment_id": paymentID})
	mustOK(t, out, "payment deleted")
	out = runToolAs(t, pool, "owner", "find_bookings", map[string]any{"phone": "0812000444"})
	mustOK(t, out, "/unpaid")
	out = runToolAs(t, pool, "owner", "list_booking_payments", map[string]any{"booking_id": bookingID})
	mustOK(t, out, "no payments match")
	out = runToolAs(t, pool, "owner", "delete_payment", map[string]any{"payment_id": paymentID})
	mustErr(t, out, "not found")
}

func TestAgentParity_ExpenseEditDelete(t *testing.T) {
	_, pool, _ := toolTestPool(t)

	out := runToolAs(t, pool, "owner", "create_expense", map[string]any{
		"category": "operasional", "amount": 10000, "note": "salah nominal",
	})
	mustOK(t, out, "recorded expense")
	expenseID := extractID(t, out)

	out = runToolAs(t, pool, "owner", "update_expense", map[string]any{
		"expense_id": expenseID, "amount": 12500, "note": "koreksi nominal",
	})
	mustOK(t, out, "expense updated")
	out = runToolAs(t, pool, "owner", "list_expenses", map[string]any{})
	mustOK(t, out, "koreksi nominal", "12.500")
	if strings.Contains(out, "salah nominal") {
		t.Fatalf("stale note survived update: %s", out)
	}

	out = runToolAs(t, pool, "owner", "delete_expense", map[string]any{"expense_id": expenseID})
	mustOK(t, out, "expense deleted")
	out = runToolAs(t, pool, "owner", "list_expenses", map[string]any{})
	mustOK(t, out, "no expenses")
	out = runToolAs(t, pool, "owner", "delete_expense", map[string]any{"expense_id": expenseID})
	mustErr(t, out, "not found")
}

func TestAgentParity_BlockEditAndBookNotes(t *testing.T) {
	ctx, pool, admin := toolTestPool(t)
	tenant := "tool-test"
	seedDayPricing(t, ctx, admin, tenant)
	court := facilityID(t, ctx, admin, tenant)
	day := dayPlus(t, 2)

	out := runToolAs(t, pool, "owner", "block_court", map[string]any{
		"facility_id": court, "block_date": day, "start_time": "07:00", "end_time": "09:00", "reason": "service",
	})
	mustOK(t, out, "blocked")
	blockID := extractID(t, out)

	out = runToolAs(t, pool, "owner", "update_block", map[string]any{
		"block_id": blockID, "end_time": "10:00", "reason": "service + ganti lampu",
	})
	mustOK(t, out, "block updated")
	out = runToolAs(t, pool, "owner", "list_blocks", map[string]any{"date": day})
	mustOK(t, out, "07:00-10:00", "ganti lampu")

	// One-sided edit that would invert the window refuses (merged check).
	out = runToolAs(t, pool, "owner", "update_block", map[string]any{
		"block_id": blockID, "start_time": "11:00",
	})
	mustErr(t, out, "end_time must be after start_time")

	// Booking notes round-trip into the row the dashboard shows.
	out = runToolAs(t, pool, "owner", "book_slot", map[string]any{
		"facility_id": court, "date": dayPlus(t, 3), "start_time": "12:00", "end_time": "13:00",
		"customer_name": "CatatanCase", "notes": "bawa raket sendiri",
	})
	mustOK(t, out, "booked")
	var notes string
	if err := admin.QueryRow(ctx,
		`SELECT notes FROM sports_bookings WHERE tenant_id=$1 AND customer_name='CatatanCase'`, tenant).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if notes != "bawa raket sendiri" {
		t.Fatalf("notes=%q want stored note", notes)
	}
}
