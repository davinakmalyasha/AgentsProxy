package reminders

import (
	"context"
	"fmt"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/internal/features"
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
