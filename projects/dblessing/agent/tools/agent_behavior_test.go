package dblessingkost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/internal/projecthooks"
	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

// Behavior coverage for the public/staff read tools and the two
// owner reminder tools (roles matrix lives in room_counts_test.go).

func TestPublicPricingAndVacantTools_DB(t *testing.T) {
	_, admin, schema, tenant, pool := setupToolDB(t)
	ctx := context.Background()
	pricing := getRoomPricingTool(pool)
	vacant := getVacantRoomsTool(pool)

	if out := pricing.Run(ctx, tenant, json.RawMessage(`{}`)); out != "belum ada tipe kamar dengan harga terdaftar" {
		t.Fatalf("empty pricing out=%q", out)
	}
	if out := vacant.Run(ctx, tenant, json.RawMessage(`{}`)); out != "tidak ada kamar kosong saat ini" {
		t.Fatalf("empty vacant out=%q", out)
	}

	seedRoom(t, admin, schema, tenant, 1, "101", "vacant")
	seedRoom(t, admin, schema, tenant, 1, "102", "occupied")
	seedRoom(t, admin, schema, tenant, 2, "201", "vacant")

	out := pricing.Run(ctx, tenant, json.RawMessage(`{}`))
	if !strings.Contains(out, "mulai Rp1500000/bulan") || !strings.Contains(out, "Tipe A: Rp1500000/bulan") {
		t.Fatalf("pricing out=%q want starting price + Tipe A line", out)
	}
	out = vacant.Run(ctx, tenant, json.RawMessage(`{}`))
	want := "total 2 kamar kosong. Tipe A Lt.1: 1 kosong; Tipe A Lt.2: 1 kosong"
	if out != want {
		t.Fatalf("vacant out=%q want %q", out, want)
	}
	// Cross-tenant reads fail generically, never leak another
	// tenant's prices or counts.
	if out := pricing.Run(ctx, "dbltool-other", json.RawMessage(`{}`)); !strings.HasPrefix(out, "error:") {
		t.Fatalf("cross-tenant pricing out=%q want generic error", out)
	}
	if out := vacant.Run(ctx, "dbltool-other", json.RawMessage(`{}`)); !strings.HasPrefix(out, "error:") {
		t.Fatalf("cross-tenant vacant out=%q want generic error", out)
	}
}

func TestSetReminderTool_DB(t *testing.T) {
	_, admin, schema, tenant, pool := setupToolDB(t)
	tool := setReminderTool(pool)
	ctx := context.Background()

	if out := tool.Run(ctx, tenant, json.RawMessage(`{}`)); out != "error: enabled (true/false) wajib" {
		t.Fatalf("missing enabled out=%q", out)
	}
	out := tool.Run(ctx, tenant, json.RawMessage(`{"enabled":false}`))
	if !strings.Contains(out, "dinonaktifkan") {
		t.Fatalf("disable out=%q", out)
	}
	var enabled bool
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT reminder_email_enabled FROM %s WHERE tenant_id=$1`,
		testutil.Table(schema, "dblessing_settings")), tenant).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled {
		t.Fatal("reminder_email_enabled=true want false after set_reminder false")
	}
	out = tool.Run(ctx, tenant, json.RawMessage(`{"enabled":true}`))
	if !strings.Contains(out, "diaktifkan") {
		t.Fatalf("enable out=%q", out)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT reminder_email_enabled FROM %s WHERE tenant_id=$1`,
		testutil.Table(schema, "dblessing_settings")), tenant).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if !enabled {
		t.Fatal("reminder_email_enabled=false want true after set_reminder true")
	}
}

func TestRunRemindersTool_DB(t *testing.T) {
	_, _, _, tenant, pool := setupToolDB(t)
	tool := runRemindersTool(pool)
	ctx := context.Background()

	// Without the reminders feature built (hook unset), the tool
	// fails honestly and points at the dashboard - never fakes a run.
	old := projecthooks.DblessingRunReminders
	t.Cleanup(func() { projecthooks.DblessingRunReminders = old })
	projecthooks.DblessingRunReminders = nil
	out := tool.Run(ctx, tenant, json.RawMessage(`{}`))
	if !strings.Contains(out, "tidak tersedia") {
		t.Fatalf("no-hook out=%q want honest unavailable", out)
	}

	projecthooks.DblessingRunReminders = func(_ context.Context, tenantID string) (projecthooks.ReminderRunSummary, error) {
		if tenantID != tenant {
			return projecthooks.ReminderRunSummary{}, errors.New("boom")
		}
		return projecthooks.ReminderRunSummary{Examined: 4, Sent: 3, Skipped: 1}, nil
	}
	out = tool.Run(ctx, tenant, json.RawMessage(`{}`))
	if !strings.Contains(out, "3 terkirim") || !strings.Contains(out, "dari 4 tagihan diperiksa") {
		t.Fatalf("run out=%q want summary figures", out)
	}
	if out := tool.Run(ctx, "dbltool-other", json.RawMessage(`{}`)); out != "error: gagal menjalankan pengingat" {
		t.Fatalf("hook failure out=%q want generic error", out)
	}
}

func TestInvoicePdfLinkTool_DB(t *testing.T) {
	_, admin, schema, tenant, pool := setupToolDB(t)
	tool := getInvoicePdfLinkTool(pool)
	ctx := context.Background()

	if out := tool.Run(ctx, tenant, json.RawMessage(`{"invoice_id":"nope"}`)); out != "error: invoice_id (UUID) wajib" {
		t.Fatalf("bad uuid out=%q", out)
	}
	missing := "00000000-0000-0000-0000-000000000001"
	if out := tool.Run(ctx, tenant, json.RawMessage(`{"invoice_id":"`+missing+`"}`)); !strings.Contains(out, "tidak ditemukan") {
		t.Fatalf("missing invoice out=%q want not found", out)
	}

	seedRoom(t, admin, schema, tenant, 1, "101", "vacant")
	var userID, roomID, leaseID, invoiceID string
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, full_name, role) VALUES ($1,'pdf@tool.test','Pdf Tenant','penyewa') RETURNING id::text`,
		testutil.Table(schema, "dblessing_users")), tenant).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE tenant_id=$1 AND room_number='101' LIMIT 1`,
		testutil.Table(schema, "dblessing_rooms")), tenant).Scan(&roomID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, user_id, room_id, start_date, monthly_rent_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'2026-12-01'::date,1500000,'active') RETURNING id::text`,
		testutil.Table(schema, "dblessing_leases")), tenant, userID, roomID).Scan(&leaseID); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,'Lt.1 · 101','2026-12-01','2026-12-31','2026-12-05',1500000,'issued') RETURNING id::text`,
		testutil.Table(schema, "dblessing_invoices")), tenant, leaseID, userID).Scan(&invoiceID); err != nil {
		t.Fatal(err)
	}

	out := tool.Run(ctx, tenant, json.RawMessage(`{"invoice_id":"`+invoiceID+`"}`))
	if !strings.Contains(out, "/api/invoices/"+invoiceID+"/pdf") {
		t.Fatalf("pdf link out=%q want portal path for %s", out, invoiceID)
	}
	// Another tenant must never receive the link for this invoice.
	out = tool.Run(ctx, "dbltool-other", json.RawMessage(`{"invoice_id":"`+invoiceID+`"}`))
	if strings.Contains(out, "/pdf") {
		t.Fatalf("cross-tenant leaked pdf link: %q", out)
	}
}
