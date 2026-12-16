package reminders

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

type fakeSent struct{ to, subject string }

type fakeMailer struct {
	mu    sync.Mutex
	sent  []fakeSent
	fail  bool
	off   bool
	delay time.Duration
}

func (f *fakeMailer) Configured() bool { return !f.off }
func (f *fakeMailer) SendEmail(_ context.Context, to, subject, _, _ string) (string, error) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return "", errors.New("smtp down")
	}
	f.sent = append(f.sent, fakeSent{to: to, subject: subject})
	return fmt.Sprintf("msg-%d", len(f.sent)), nil
}

var fakeMailerInstance *fakeMailer

func todayWIBTest() time.Time {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	now := time.Now().In(loc)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
}

func seedInvoiceDueInDays(t *testing.T, h *harness, schema, tenant string, daysOffset int, amount int64) {
	t.Helper()
	ctx := context.Background()
	var userID string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email='tenant@a.test'`,
		testutil.Table(schema, "dblessing_users"))).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	// Reuse the penyewa's single active lease if present (one active
	// lease per user); only the first seed creates room+lease.
	var leaseID, roomLabel string
	err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT l.id::text, ('Lt.' || r.floor::text || ' · ' || r.room_number)
		   FROM %s l JOIN %s r ON r.id = l.room_id
		  WHERE l.tenant_id=$1 AND l.user_id=$2::uuid AND l.status='active' LIMIT 1`,
		testutil.Table(schema, "dblessing_leases"),
		testutil.Table(schema, "dblessing_rooms")), tenant, userID).Scan(&leaseID, &roomLabel)
	if err != nil {
		var typeID, roomID string
		if err := h.admin.QueryRow(ctx, fmt.Sprintf(
			`INSERT INTO %s (tenant_id, name, base_price_idr) VALUES ($1,'Tipe A',$2) RETURNING id::text`,
			testutil.Table(schema, "dblessing_room_types")), tenant, amount).Scan(&typeID); err != nil {
			t.Fatal(err)
		}
		if err := h.admin.QueryRow(ctx, fmt.Sprintf(
			`INSERT INTO %s (tenant_id, room_type_id, floor, room_number, status)
			 VALUES ($1,$2::uuid,1,'101','occupied') RETURNING id::text`,
			testutil.Table(schema, "dblessing_rooms")), tenant, typeID).Scan(&roomID); err != nil {
			t.Fatal(err)
		}
		roomLabel = "Lt.1 · 101"
		if err := h.admin.QueryRow(ctx, fmt.Sprintf(
			`INSERT INTO %s (tenant_id, user_id, room_id, start_date, monthly_rent_idr, status)
			 VALUES ($1,$2::uuid,$3::uuid,'2026-01-01'::date,$4,'active') RETURNING id::text`,
			testutil.Table(schema, "dblessing_leases")), tenant, userID, roomID, amount).Scan(&leaseID); err != nil {
			t.Fatal(err)
		}
	}
	due := todayWIBTest().AddDate(0, 0, daysOffset)
	periodStart := due.AddDate(0, 0, -30)
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, status)
		 VALUES ($1,$2::uuid,$3::uuid,$4,$5::date,$6::date,$7::date,$8,'issued')`,
		testutil.Table(schema, "dblessing_invoices")),
		tenant, leaseID, userID, roomLabel,
		periodStart.Format("2006-01-02"), due.Format("2006-01-02"), due.Format("2006-01-02"), amount); err != nil {
		t.Fatal(err)
	}
}

func countNotifications(t *testing.T, h *harness, schema, email string) int {
	t.Helper()
	var n int
	if err := h.admin.QueryRow(context.Background(), fmt.Sprintf(
		`SELECT COUNT(*) FROM %s n JOIN %s u ON u.id = n.user_id WHERE u.email=$1`,
		testutil.Table(schema, "dblessing_notifications"),
		testutil.Table(schema, "dblessing_users")), email).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestReminders_RunStageMatrixAndDedupe(t *testing.T) {
	fakeMailerInstance = &fakeMailer{}
	h := setup(t)
	seedInvoiceDueInDays(t, h, h.schemaA, tenantA, 3, 1000000)  // h_minus_3 -> email
	seedInvoiceDueInDays(t, h, h.schemaA, tenantA, 1, 1000000)  // h_minus_1 -> inbox
	seedInvoiceDueInDays(t, h, h.schemaA, tenantA, -3, 1000000) // h_plus_3 -> email + staff inbox
	seedInvoiceDueInDays(t, h, h.schemaA, tenantA, -7, 1000000) // h_plus_7 -> email + owner inbox

	// Pegawai cannot run generation.
	code, _, _ := doReq(t, h.router, "POST", "/reminders/run", reqOpts{session: h.tokStaffA, body: `{}`})
	if code != http.StatusForbidden {
		t.Fatalf("pegawai run code=%d want 403", code)
	}

	code, m, raw := doReq(t, h.router, "POST", "/reminders/run", reqOpts{session: h.tokOwnerA, body: `{}`})
	if code != http.StatusOK {
		t.Fatalf("run code=%d body=%s", code, raw)
	}
	if m["examined"] != float64(4) || m["sent"] != float64(6) {
		t.Fatalf("summary=%v want examined=4 sent=6", m)
	}
	fakeMailerInstance.mu.Lock()
	sentCount := len(fakeMailerInstance.sent)
	fakeMailerInstance.mu.Unlock()
	if sentCount != 3 {
		t.Fatalf("emails sent=%d want 3 (h-3, h+3, h+7)", sentCount)
	}
	// Inbox: tenant got h-1 (1); staff got h+3 (owner+pegawai=2 rows
	// across users); owner got h+7 (1).
	if n := countNotifications(t, h, h.schemaA, "tenant@a.test"); n != 1 {
		t.Fatalf("penyewa notifications=%d want 1", n)
	}
	if n := countNotifications(t, h, h.schemaA, "staff@a.test"); n != 1 {
		t.Fatalf("staff notifications=%d want 1 (h_plus_3 staff inbox)", n)
	}
	if n := countNotifications(t, h, h.schemaA, "owner@a.test"); n != 2 {
		t.Fatalf("owner notifications=%d want 2 (h_plus_3 staff + h_plus_7 owner)", n)
	}

	// Re-run: everything deduped by the ledger.
	code, m, raw = doReq(t, h.router, "POST", "/reminders/run", reqOpts{session: h.tokOwnerA, body: `{}`})
	if code != http.StatusOK || m["sent"] != float64(0) || m["skipped"] != float64(6) {
		t.Fatalf("rerun code=%d body=%s want sent=0 skipped=6", code, raw)
	}
	fakeMailerInstance.mu.Lock()
	sentCount = len(fakeMailerInstance.sent)
	fakeMailerInstance.mu.Unlock()
	if sentCount != 3 {
		t.Fatalf("emails after rerun=%d want 3 (no duplicates)", sentCount)
	}

	// Ledger list for staff shows sent rows.
	code, m, _ = doReq(t, h.router, "GET", "/reminders/?status=sent", reqOpts{session: h.tokStaffA})
	if code != http.StatusOK || m["total"] != float64(6) {
		t.Fatalf("ledger sent total=%v want 6", m["total"])
	}
}

func TestReminders_UnconfiguredMailerRecordsSkipped(t *testing.T) {
	fakeMailerInstance = &fakeMailer{off: true}
	h := setup(t)
	seedInvoiceDueInDays(t, h, h.schemaA, tenantA, 3, 1000000)

	code, m, raw := doReq(t, h.router, "POST", "/reminders/run", reqOpts{session: h.tokOwnerA, body: `{}`})
	if code != http.StatusOK {
		t.Fatalf("run code=%d body=%s", code, raw)
	}
	if m["sent"] != float64(0) || m["skipped"] != float64(1) {
		t.Fatalf("summary=%v want sent=0 skipped=1 (honest not-configured)", m)
	}
	var status string
	if err := h.admin.QueryRow(context.Background(), fmt.Sprintf(
		`SELECT status FROM %s LIMIT 1`,
		testutil.Table(h.schemaA, "dblessing_reminder_sends"))).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "skipped_not_configured" {
		t.Fatalf("ledger status=%q want skipped_not_configured", status)
	}
}

func TestReminders_FailingMailerRetriesThenDead(t *testing.T) {
	fakeMailerInstance = &fakeMailer{fail: true}
	h := setup(t)
	seedInvoiceDueInDays(t, h, h.schemaA, tenantA, -3, 1000000)

	run := func() (int, map[string]any) {
		code, m, _ := doReq(t, h.router, "POST", "/reminders/run", reqOpts{session: h.tokOwnerA, body: `{}`})
		return code, m
	}
	ledger := func() (string, int) {
		var status string
		var attempts int
		if err := h.admin.QueryRow(context.Background(), fmt.Sprintf(
			`SELECT status, attempts FROM %s WHERE channel='email'`,
			testutil.Table(h.schemaA, "dblessing_reminder_sends"))).Scan(&status, &attempts); err != nil {
			t.Fatal(err)
		}
		return status, attempts
	}

	code, m := run()
	if code != http.StatusOK || m["failed"] != float64(1) {
		t.Fatalf("run1 code=%d summary=%v want failed=1", code, m)
	}
	if st, at := ledger(); st != "failed" || at != 1 {
		t.Fatalf("after run1 ledger=%q attempts=%d want failed/1", st, at)
	}
	code, m = run()
	if code != http.StatusOK || m["failed"] != float64(1) {
		t.Fatalf("run2 code=%d summary=%v want failed=1", code, m)
	}
	code, m = run()
	if code != http.StatusOK || m["dead"] != float64(1) {
		t.Fatalf("run3 code=%d summary=%v want dead=1", code, m)
	}
	if st, at := ledger(); st != "dead" || at != 3 {
		t.Fatalf("after run3 ledger=%q attempts=%d want dead/3 (persisted)", st, at)
	}
	// Persisted dead: further runs skip without recounting.
	code, m = run()
	if code != http.StatusOK || m["dead"] != float64(0) {
		t.Fatalf("run4 code=%d summary=%v want dead=0 (already persisted)", code, m)
	}
}

func TestReminders_LateFeeAppliedOnceAfterGrace(t *testing.T) {
	fakeMailerInstance = &fakeMailer{}
	h := setup(t)
	ctx := context.Background()
	// Fixed Rp50.000 fee after a 3-day grace.
	if _, err := h.admin.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, late_fee_enabled, late_fee_grace_days, late_fee_amount_idr)
		 VALUES ($1,true,3,50000) ON CONFLICT (tenant_id) DO NOTHING`,
		testutil.Table(h.schemaA, "dblessing_settings")), tenantA); err != nil {
		t.Fatal(err)
	}
	seedInvoiceDueInDays(t, h, h.schemaA, tenantA, -10, 1000000) // overdue beyond grace
	seedInvoiceDueInDays(t, h, h.schemaA, tenantA, -1, 1000000)  // overdue within grace

	code, _, raw := doReq(t, h.router, "POST", "/reminders/run", reqOpts{session: h.tokOwnerA, body: `{}`})
	if code != http.StatusOK {
		t.Fatalf("run code=%d body=%s", code, raw)
	}
	countFees := func() int {
		var n int
		if err := h.admin.QueryRow(ctx, fmt.Sprintf(
			`SELECT COUNT(*) FROM %s WHERE kind='late_fee'`,
			testutil.Table(h.schemaA, "dblessing_invoice_items"))).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := countFees(); n != 1 {
		t.Fatalf("late_fee items=%d want 1 (only the beyond-grace invoice)", n)
	}
	var total int64
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT SUM(total_idr) FROM %s WHERE tenant_id=$1`,
		testutil.Table(h.schemaA, "dblessing_invoices")), tenantA).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 2050000 {
		t.Fatalf("invoice totals=%d want 2050000 (2x1000000 + 50000 fee)", total)
	}
	// Second run must not double-apply.
	code, _, raw = doReq(t, h.router, "POST", "/reminders/run", reqOpts{session: h.tokOwnerA, body: `{}`})
	if code != http.StatusOK {
		t.Fatalf("rerun code=%d body=%s", code, raw)
	}
	if n := countFees(); n != 1 {
		t.Fatalf("late_fee items after rerun=%d want 1 (idempotent)", n)
	}
}

func TestReminders_ConcurrentRunRefused(t *testing.T) {
	fakeMailerInstance = &fakeMailer{delay: 600 * time.Millisecond}
	h := setup(t)
	seedInvoiceDueInDays(t, h, h.schemaA, tenantA, 0, 1000000)
	hh := &handler{pool: h.pool, mailer: fakeMailerInstance, frontendURL: "https://contoh.test"}

	first := make(chan error, 1)
	go func() {
		_, err := hh.generateForTenant(context.Background(), tenantA, dblshared.AuditActor{Role: "system"})
		first <- err
	}()
	// Give the first run time to claim the lock and enter Phase B.
	time.Sleep(200 * time.Millisecond)
	_, err := hh.generateForTenant(context.Background(), tenantA, dblshared.AuditActor{Role: "system"})
	if !errors.Is(err, errRunInProgress) {
		t.Fatalf("concurrent run err=%v want errRunInProgress", err)
	}
	if err := <-first; err != nil {
		t.Fatalf("first run err=%v want nil", err)
	}
}

func TestReminders_PenyewaRoleGates(t *testing.T) {
	fakeMailerInstance = &fakeMailer{}
	h := setup(t)

	code, m, raw := doReq(t, h.router, "GET", "/reminders/", reqOpts{session: h.tokTenantA})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa list reminders code=%d body=%s want 403", code, raw)
	}
	if c, _ := m["code"].(string); c == "" {
		t.Fatalf("penyewa list reminders missing error code body=%s", raw)
	}

	code, m, raw = doReq(t, h.router, "POST", "/reminders/run", reqOpts{session: h.tokTenantA, body: `{}`})
	if code != http.StatusForbidden {
		t.Fatalf("penyewa run reminders code=%d body=%s want 403", code, raw)
	}
	if c, _ := m["code"].(string); c == "" {
		t.Fatalf("penyewa run reminders missing error code body=%s", raw)
	}
}
