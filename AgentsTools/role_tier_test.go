// Tool-tier isolation tests.
//
// REGRESSION: /v1/agent/client-chat is the public landing widget. It
// carries NO credential and takes tenant_id from the request body, so
// the caller chooses which tenant the tools run against. It previously
// used the "client" toolset, whose allowlist includes list_bookings
// (customer names, times, statuses) and query_attendance (visit
// counts) — legitimate for an authenticated X-Client-Token integration,
// where RLS pins the tenant, but a cross-tenant PII disclosure for a
// public endpoint that accepted any tenant id.
//
// The fix is a distinct "anon" tier. These tests pin the boundary so a
// future change to either the allowlist or the ToolSet construction
// cannot silently reopen it.
package agentstools_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	_ "github.com/davinakmalyasha/agents-proxy/projects/centrum/agent/tools"
)

// toolsThatReadTenantRows must never be reachable from a tier that runs
// without a verified credential. If you add a tool that queries tenant
// data, add it here — the test will fail until you classify it.
func toolsThatReadTenantRows() []string {
	return []string{
		"list_bookings",
		"query_attendance",
		"query_income",
		"query_net_profit",
		"query_range_summary",
		"top_customers",
		"closing_report",
		"query_kantin_summary",
		"check_stock",
		"book_slot",
		"cancel_booking",
		"adjust_stock",
		"topup_member",
		"record_staff_payment",
		"list_staff_payments",
		"export_report_excel",
		"search_member",
		"search_customer",
		"find_bookings",
		"list_blocks",
		"list_series",
		"list_expenses",
		"create_kantin_product",
		"void_kantin_sale",
		"block_court",
		"unblock_court",
		"record_booking_payment",
		"set_booking_status",
		"create_expense",
		"create_series",
		"manage_series",
		"reschedule_booking",
		"register_member",
		"register_customer",
		"update_customer_notes",
		"record_kantin_sale",
		"update_kantin_product",
		"delete_kantin_product",
		"list_booking_payments",
		"delete_payment",
		"update_payment",
		"update_expense",
		"delete_expense",
		"update_block",
	}
}

func TestAnonTier_CannotReachTenantRows(t *testing.T) {
	anon := agentstools.NewToolSetFor(nil, "centrum", "anon")
	for _, name := range toolsThatReadTenantRows() {
		if _, ok := anon.Get(name); ok {
			t.Errorf("anon toolset exposes %q, which reads tenant rows", name)
		}
	}
}

func TestAnonTier_AllowlistIsEmptyOfRowReaders(t *testing.T) {
	allowed := agentstools.AllowedToolsFor("anon")
	for name := range allowed {
		for _, row := range toolsThatReadTenantRows() {
			if name == row {
				t.Errorf("agentstools.AllowedToolsFor(anon) permits %q", name)
			}
		}
	}
}

// The public widget still needs to answer real questions, so the tier
// must not be empty — an all-denied bot is a regression, not a fix.
func TestAnonTier_StillAnswersPublicQuestions(t *testing.T) {
	anon := agentstools.NewToolSetFor(nil, "centrum", "anon")
	for _, want := range []string{"get_pricing", "get_availability"} {
		if _, ok := anon.Get(want); !ok {
			t.Errorf("anon toolset lost %q; the landing widget needs it", want)
		}
	}
	if defs := anon.Definitions(); len(defs) == 0 {
		t.Error("anon toolset is empty; the model would have nothing to call")
	}
}

// The two gates that protect dispatch (see RunWithRole): the role
// allowlist AND the ToolSet. This reproduces exactly how ClientChat
// wires them — role "client" for prompt/caps, ToolSet "anon" for tools —
// and asserts the ToolSet gate is what stops a tenant-row tool.
func TestClientChatWiring_AnonToolsetBlocksRowsDespiteClientRole(t *testing.T) {
	ts := agentstools.NewToolSetFor(nil, "centrum", "anon") // what ClientChat constructs
	role := "client"                                        // what ClientChat passes to RunWithRole

	// Gate 1 (role allowlist) would permit these - that is fine, gate 2
	// is the one that must hold.
	for _, name := range []string{"list_bookings", "query_attendance"} {
		if !agentstools.AllowedToolsFor(role)[name] {
			t.Logf("note: gate 1 already blocks %q", name)
		}
		if _, ok := ts.Get(name); ok {
			t.Fatalf("gate 2 FAILED: %q is reachable from the anon toolset", name)
		}
	}

	// And the permitted tool still resolves.
	if _, ok := ts.Get("get_availability"); !ok {
		t.Error("anon toolset must still expose get_availability")
	}
}

// The authenticated client tier must KEEP its data tools: that tier
// exists for API/agent integrations whose token pins the tenant via RLS.
func TestClientTier_KeepsItsDataTools(t *testing.T) {
	client := agentstools.NewToolSetFor(nil, "centrum", "client")
	for _, want := range []string{"list_bookings", "get_pricing", "get_availability"} {
		if _, ok := client.Get(want); !ok {
			t.Errorf("client tier lost %q; that would break API integrations", want)
		}
	}
	// But it still must not reach money/credential tools.
	for _, forbidden := range []string{"export_report_excel", "query_net_profit", "topup_member", "create_kantin_product", "record_booking_payment", "void_kantin_sale", "search_customer"} {
		if _, ok := client.Get(forbidden); ok {
			t.Errorf("client tier must not expose %q", forbidden)
		}
	}
}

func TestOwnerTier_IsUnrestricted(t *testing.T) {
	owner := agentstools.NewToolSetFor(nil, "centrum", "owner")
	for _, want := range []string{"list_bookings", "query_net_profit", "export_report_excel"} {
		if _, ok := owner.Get(want); !ok {
			t.Errorf("owner tier lost %q", want)
		}
	}
}

// Pegawai gets the daily-ops tools (mirroring the staff dashboard
// surfaces) but never the owner-only money/subscription actions —
// the same boundary the backend features enforce with RequireOwner.
func TestPegawaiTier_ToolBoundary(t *testing.T) {
	pegawai := agentstools.NewToolSetFor(nil, "centrum", "pegawai")
	for _, want := range []string{
		"search_member", "search_customer", "find_bookings", "list_blocks",
		"list_series", "create_kantin_product", "update_kantin_product",
		"record_kantin_sale", "record_booking_payment",
		"set_booking_status", "reschedule_booking", "register_member",
		"register_customer", "update_customer_notes",
	} {
		if _, ok := pegawai.Get(want); !ok {
			t.Errorf("pegawai tier lost %q", want)
		}
	}
	for _, forbidden := range []string{
		"void_kantin_sale", "block_court", "unblock_court", "update_block",
		"delete_kantin_product", "list_booking_payments", "delete_payment", "update_payment",
		"create_expense", "list_expenses", "update_expense", "delete_expense",
		"create_series", "manage_series",
		"query_net_profit", "query_range_summary", "query_kantin_summary",
		"top_customers", "export_report_excel", "topup_member",
		"record_staff_payment", "set_reminder",
	} {
		if _, ok := pegawai.Get(forbidden); ok {
			t.Errorf("pegawai tier exposes owner-only %q", forbidden)
		}
	}
}

// Per-tool Roles overrides let a project grant its own differently-named
// tools to staff tiers without editing the platform allowlists, and deny
// a default-listed tool. Owner always sees everything regardless.
func TestToolRoleOverrides(t *testing.T) {
	// Register a throwaway tool under a test tenant with overrides.
	agentstools.Register("roleoverride-test", "custom_staff_tool", func(pool *pgxpool.Pool) agentstools.Tool {
		return agentstools.Tool{
			Name:        "custom_staff_tool",
			Description: "test staff tool",
			Run:         func(ctx context.Context, tenantID string, args json.RawMessage) string { return "{}" },
			Roles:       map[string]bool{"pegawai": true, "anon": false},
		}
	})
	peg := agentstools.NewToolSetFor(nil, "roleoverride-test", "pegawai")
	if _, ok := peg.Get("custom_staff_tool"); !ok {
		t.Error("pegawai override true not honored")
	}
	anon := agentstools.NewToolSetFor(nil, "roleoverride-test", "anon")
	if _, ok := anon.Get("custom_staff_tool"); ok {
		t.Error("anon override false not honored")
	}
	own := agentstools.NewToolSetFor(nil, "roleoverride-test", "owner")
	if _, ok := own.Get("custom_staff_tool"); !ok {
		t.Error("owner must always see every tool")
	}
	// Default deny: a centro tool not in any override and not in the
	// platform pegawai list stays hidden from pegawai.
	if _, ok := agentstools.NewToolSetFor(nil, "centrum", "pegawai").Get("record_staff_payment"); ok {
		t.Error("record_staff_payment must stay owner-only for pegawai")
	}
}

func TestUnknownRoleGetsNothing(t *testing.T) {
	ts := agentstools.NewToolSetFor(nil, "centrum", "not-a-role")
	if defs := ts.Definitions(); len(defs) != 0 {
		t.Errorf("unknown role got %d tools, want 0", len(defs))
	}
}

// A tool in the anon tier must still refuse to run against a tenant it
// was not scoped to. Deliberately does NOT execute a DB tool here:
// agentstools.NewToolSetFor(nil, …) builds tools with a nil pool, so Run would panic
// on the connection rather than prove anything about scoping. The
// scoping guarantee is RLS plus the per-tool `WHERE tenant_id = $1`,
// covered by the feature isolation tests in internal/features/….
//
// What this DOES pin: the anon tier exposes no tool that reads tenant
// rows, so there is nothing here for a caller-chosen tenant to leak
// through, and the tier is non-empty so the widget still works.
func TestAnonTier_ExposesNoRowReaderToScopeAbuse(t *testing.T) {
	anon := agentstools.NewToolSetFor(nil, "centrum", "anon")
	for _, name := range anon.Definitions() {
		for _, row := range toolsThatReadTenantRows() {
			if name == row {
				t.Errorf("anon exposes %q, which reads tenant rows", name)
			}
		}
	}
}
