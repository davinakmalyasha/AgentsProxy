package shared_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/db"
	"github.com/davinakmalyasha/agents-proxy/internal/projecthooks"
	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

// DispatchPush resolves recipient ids to active emails in the tenant
// schema and hands each job to the installed sender. Exercises the
// uuid[] lookup against a real runtime pool (row-level security on).
func TestDispatchPush_ResolvesActiveRecipients(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping integration test")
	}
	adminDSN := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if adminDSN == "" {
		adminDSN = dsn
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	adminPool, err := db.NewPool(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adminPool.Close)
	testutil.Migrate(t, adminPool)

	tenant := "dblpush-a"
	if _, err := adminPool.Exec(ctx, `DELETE FROM clients WHERE tenant_id = $1`, tenant); err != nil {
		t.Fatal(err)
	}
	schema := testutil.CloneTenantSchema(t, ctx, adminPool, tenant)
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO clients (name, tenant_id, token_hash, monthly_quota_tokens, status, vertical, features, db_schema)
		VALUES ('push test', $1, $2, 1000, 'active', 'property', ARRAY['records','notifications'], $3)`,
		tenant, strings.Repeat("a", 64), schema); err != nil {
		t.Fatal(err)
	}

	insertUser := func(email string, active bool) string {
		t.Helper()
		var id string
		if err := adminPool.QueryRow(ctx, fmt.Sprintf(`
			INSERT INTO %s (tenant_id, email, role, full_name, is_active)
			VALUES ($1, $2, 'penyewa', 'Push Test', $3) RETURNING id::text`,
			testutil.Table(schema, "dblessing_users")), tenant, email, active).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	activeID := insertUser("active@push.test", true)
	inactiveID := insertUser("inactive@push.test", false)

	// Swap in a recording sender for the duration of this test.
	prev := projecthooks.PushSender
	type sent struct {
		tenant, ref string
		payload     projecthooks.PushPayload
	}
	var mu sync.Mutex
	var got []sent
	projecthooks.PushSender = func(ctx context.Context, tenantID, userRef string, p projecthooks.PushPayload) error {
		mu.Lock()
		got = append(got, sent{tenantID, userRef, p})
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { projecthooks.PushSender = prev })

	runtimePool := testutil.RuntimePool(t, ctx, dsn)
	shared.DispatchPush(ctx, runtimePool, tenant, []shared.PushJob{
		{UserID: activeID, Title: "Halo", Body: "Isi", URL: "/penghuni/pengumuman", Tag: "tag-1"},
		{UserID: activeID, Title: "Halo 2", Body: "Isi 2", URL: "/penghuni/pengumuman", Tag: "tag-2"},
		{UserID: inactiveID, Title: "Tidak boleh", Body: "x", URL: "/", Tag: "tag-3"},
		{UserID: "00000000-0000-0000-0000-000000000099", Title: "Hantu", Body: "x", URL: "/", Tag: "tag-4"},
	})

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("sent %d pushes want 2 (active recipient only): %+v", len(got), got)
	}
	for _, s := range got {
		if s.tenant != tenant || s.ref != "active@push.test" {
			t.Fatalf("unexpected recipient: %+v", s)
		}
		if s.payload.Title == "" || s.payload.URL != "/penghuni/pengumuman" {
			t.Fatalf("payload lost: %+v", s.payload)
		}
	}
	// Nil hook = no-op (VAPID unset), never a panic.
	projecthooks.PushSender = nil
	shared.DispatchPush(ctx, runtimePool, tenant, []shared.PushJob{{UserID: activeID, Title: "x"}})
}
