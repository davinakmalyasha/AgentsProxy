package reminders

import (
	"context"
	"fmt"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/projecthooks"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

// The scheduled path runs generateForTenant with a synthetic system
// actor: ledger rows are claimed and the audit row carries
// actor_role='system' with no human identity.
func TestScheduled_GenerateForTenantSystemActor(t *testing.T) {
	h := setup(t)
	seedInvoiceDueInDays(t, h, h.schemaA, tenantA, 0, 1500000) // due today → "due" stage

	handler := newHandler(features.BuilderDeps{Pool: h.pool})
	ctx := context.Background()
	summary, err := handler.generateForTenant(ctx, tenantA, dblshared.AuditActor{Role: "system"})
	if err != nil {
		t.Fatalf("generateForTenant: %v", err)
	}
	if summary.Examined < 1 {
		t.Fatalf("examined=%d want >=1 (summary %+v)", summary.Examined, summary)
	}

	var actorRole, actorUser string
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT actor_role, actor_user_id FROM %s WHERE tenant_id=$1 AND action='reminder.run' ORDER BY created_at DESC LIMIT 1`,
		testutil.Table(h.schemaA, "dblessing_audit_log")), tenantA).Scan(&actorRole, &actorUser); err != nil {
		t.Fatal(err)
	}
	if actorRole != "system" || actorUser != "" {
		t.Fatalf("audit actor role=%q user=%q want system/empty", actorRole, actorUser)
	}

	var sends int
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE tenant_id=$1`,
		testutil.Table(h.schemaA, "dblessing_reminder_sends")), tenantA).Scan(&sends); err != nil {
		t.Fatal(err)
	}
	if sends < 1 {
		t.Fatalf("reminder_sends=%d want >=1 ledger row", sends)
	}

	// Idempotent second run: no new ledger rows, no error.
	summary2, err := handler.generateForTenant(ctx, tenantA, dblshared.AuditActor{Role: "system"})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if summary2.Examined < 1 {
		t.Fatalf("second run examined=%d", summary2.Examined)
	}
	var sends2 int
	if err := h.admin.QueryRow(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE tenant_id=$1`,
		testutil.Table(h.schemaA, "dblessing_reminder_sends")), tenantA).Scan(&sends2); err != nil {
		t.Fatal(err)
	}
	if sends2 != sends {
		t.Fatalf("ledger grew on rerun: %d -> %d", sends, sends2)
	}
}

// Push dispatch: an H-1 inbox delivery (tenant self) must produce a
// post-commit Web Push job resolved by email, with the tenant URL.
func TestScheduled_PushDispatchOnInbox(t *testing.T) {
	h := setup(t)
	seedInvoiceDueInDays(t, h, h.schemaA, tenantA, 1, 1500000) // due tomorrow → h_minus_1 inboxSelf

	type captured struct {
		tenantID string
		ref      string
		title    string
		url      string
		tag      string
	}
	var got []captured
	projecthooks.PushSender = func(ctx context.Context, tenantID, userRef string, p projecthooks.PushPayload) error {
		got = append(got, captured{tenantID, userRef, p.Title, p.URL, p.Tag})
		return nil
	}
	t.Cleanup(func() { projecthooks.PushSender = nil })

	handler := newHandler(features.BuilderDeps{Pool: h.pool})
	if _, err := handler.generateForTenant(context.Background(), tenantA, dblshared.AuditActor{Role: "system"}); err != nil {
		t.Fatalf("generateForTenant: %v", err)
	}
	found := false
	for _, c := range got {
		if c.ref == "tenant@a.test" && c.tenantID == tenantA && c.url == "/penghuni/pembayaran" && c.tag != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected tenant push job (email-resolved, tenant URL); got %+v", got)
	}

	// Second run: inbox dedupe means no new row → no new push.
	n := len(got)
	if _, err := handler.generateForTenant(context.Background(), tenantA, dblshared.AuditActor{Role: "system"}); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(got) != n {
		t.Fatalf("push re-sent on rerun: %d -> %d calls", n, len(got))
	}
}
