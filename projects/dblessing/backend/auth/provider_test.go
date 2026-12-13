package auth_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/db"
	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/auth"
	"github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/testutil"
)

type fixture struct {
	ctx      context.Context
	admin    *pgxpool.Pool
	runtime  *pgxpool.Pool
	provider authapi.Provider
	schema   string
	tenant   string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping provider test")
	}
	adminDSN := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if adminDSN == "" {
		adminDSN = dsn
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	t.Cleanup(cancel)
	admin, err := db.NewPool(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	testutil.Migrate(t, admin)

	const tenant = "dblauth"
	cleanup := func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		_, _ = admin.Exec(cctx, `DELETE FROM public.clients WHERE tenant_id=$1`, tenant)
	}
	cleanup()
	t.Cleanup(cleanup)

	schema := testutil.CloneTenantSchema(t, ctx, admin, tenant)
	if _, err := admin.Exec(ctx,
		`INSERT INTO public.clients
		   (name, tenant_id, token_hash, monthly_quota_tokens, status, vertical, features, db_schema)
		 VALUES ('provider test', $1, 'hash-auth-prov', 1000, 'active', 'property', ARRAY['records'], $2)`,
		tenant, schema); err != nil {
		t.Fatal(err)
	}
	runtimePool := testutil.RuntimePool(t, ctx, dsn)
	return &fixture{
		ctx:      ctx,
		admin:    admin,
		runtime:  runtimePool,
		provider: auth.New(runtimePool),
		schema:   schema,
		tenant:   tenant,
	}
}

func (f *fixture) addUser(t *testing.T, email, password, role, name string, active bool) string {
	t.Helper()
	hash, err := authapi.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err := f.admin.QueryRow(f.ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, password_hash, role, full_name, is_active)
		 VALUES ($1,$2,$3,$4,$5,$6) RETURNING id::text`,
		testutil.Table(f.schema, "dblessing_users")),
		f.tenant, email, hash, role, name, active).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestProviderAuthenticateAndProfile(t *testing.T) {
	f := setup(t)
	id := f.addUser(t, "owner@test.dev", "sekret123", "owner", "Owner", true)

	cred, err := f.provider.Authenticate(f.ctx, f.tenant, "owner@test.dev")
	if err != nil {
		t.Fatal(err)
	}
	if cred.User.ID != id || cred.User.Role != "owner" || !cred.Active {
		t.Fatalf("credentials=%+v active=%v", cred.User, cred.Active)
	}
	if !authapi.VerifyPassword(cred.PasswordHash, "sekret123") {
		t.Fatal("returned hash does not verify")
	}

	u, err := f.provider.Profile(f.ctx, f.tenant, id)
	if err != nil {
		t.Fatal(err)
	}
	if u.Email != "owner@test.dev" || u.TenantID != f.tenant || u.FullName != "Owner" {
		t.Fatalf("profile=%+v", u)
	}

	if _, err := f.provider.Authenticate(f.ctx, f.tenant, "missing@test.dev"); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("missing user err=%v", err)
	}
	if _, err := f.provider.Authenticate(f.ctx, "other-tenant", "owner@test.dev"); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("wrong tenant err=%v", err)
	}
	if _, err := f.provider.Profile(f.ctx, "other-tenant", id); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("cross-tenant profile err=%v", err)
	}

	if _, err := f.admin.Exec(f.ctx, fmt.Sprintf(
		`UPDATE %s SET is_active=false WHERE id=$1::uuid`,
		testutil.Table(f.schema, "dblessing_users")), id); err != nil {
		t.Fatal(err)
	}
	inactive, err := f.provider.Authenticate(f.ctx, f.tenant, "owner@test.dev")
	if err != nil {
		t.Fatalf("inactive user lookup err=%v", err)
	}
	if inactive.Active {
		t.Fatal("inactive user returned Active=true")
	}
	if _, err := f.provider.Profile(f.ctx, f.tenant, id); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("inactive profile err=%v", err)
	}
}

func TestProviderRegisterAndRoleRules(t *testing.T) {
	f := setup(t)
	hash, err := authapi.HashPassword("sekret123")
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.provider.Register(f.ctx, f.tenant, authapi.RegisterInput{
		Email:        "Staff@Test.Dev",
		PasswordHash: hash,
		Role:         "pegawai",
		FullName:     "Staff",
		Phone:        "0812",
	})
	if err != nil {
		t.Fatal(err)
	}
	if u.Email != "staff@test.dev" || u.Role != "pegawai" || u.TenantID != f.tenant {
		t.Fatalf("registered=%+v", u)
	}
	if _, err := f.provider.Register(f.ctx, f.tenant, authapi.RegisterInput{
		Email: "staff@test.dev", PasswordHash: hash, Role: "pegawai",
	}); !errors.Is(err, authapi.ErrEmailTaken) {
		t.Fatalf("duplicate err=%v", err)
	}
	if _, err := f.provider.Register(f.ctx, f.tenant, authapi.RegisterInput{
		Email: "admin@test.dev", PasswordHash: hash, Role: "admin",
	}); !errors.Is(err, authapi.ErrInvalidRole) {
		t.Fatalf("role err=%v", err)
	}
}

func TestProviderFollowsTenantSchemaNotBase(t *testing.T) {
	f := setup(t)
	// A row with the same tenant id in the base schema must stay invisible:
	// the provider resolves clients.db_schema, which points at the clone.
	const email = "base-only@test.dev"
	hash, _ := authapi.HashPassword("sekret123")
	var baseID string
	if err := f.admin.QueryRow(f.ctx,
		`INSERT INTO `+testutil.Table(testutil.SourceSchema, "dblessing_users")+`
		   (tenant_id, email, password_hash, role, full_name)
		 VALUES ($1,$2,$3,'owner','Base') RETURNING id::text`,
		f.tenant, email, hash).Scan(&baseID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.admin.Exec(context.Background(),
			`DELETE FROM `+testutil.Table(testutil.SourceSchema, "dblessing_users")+` WHERE id=$1::uuid`, baseID)
	})

	if _, err := f.provider.Authenticate(f.ctx, f.tenant, email); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("base-schema user leaked into clone lookup: %v", err)
	}
}

func TestProviderRejectsPausedTenant(t *testing.T) {
	f := setup(t)
	id := f.addUser(t, "owner@test.dev", "sekret123", "owner", "Owner", true)
	if _, err := f.admin.Exec(f.ctx,
		`UPDATE public.clients SET status='paused' WHERE tenant_id=$1`, f.tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := f.provider.Authenticate(f.ctx, f.tenant, "owner@test.dev"); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("paused authenticate err=%v", err)
	}
	if _, err := f.provider.Profile(f.ctx, f.tenant, id); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("paused profile err=%v", err)
	}
}

func TestProviderPenyewaAndGoogleOnlyAccounts(t *testing.T) {
	f := setup(t)
	hash, err := authapi.HashPassword("sekret123")
	if err != nil {
		t.Fatal(err)
	}
	// Provider-level Register is a backstop: owner|pegawai ONLY
	// (centrum parity). Penyewa rows are minted solely by the users
	// feature's hardcoded-role INSERT.
	if _, err := f.provider.Register(f.ctx, f.tenant, authapi.RegisterInput{
		Email: "Tenant@Test.Dev", PasswordHash: hash, Role: "penyewa", FullName: "Tenant",
	}); !errors.Is(err, authapi.ErrInvalidRole) {
		t.Fatalf("penyewa register err=%v want ErrInvalidRole", err)
	}
	// Direct insert (the users-feature path) creates a working penyewa.
	penyewaID := f.addUser(t, "tenant@test.dev", "sekret123", "penyewa", "Tenant", true)
	if penyewaID == "" {
		t.Fatal("penyewa insert returned empty id")
	}

	// Google-only account: NULL password_hash. Password Authenticate must
	// come back inactive with an empty hash (uniform invalid at the HTTP
	// layer), while Profile still resolves the live user.
	if _, err := f.admin.Exec(f.ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, password_hash, google_sub, role, full_name, is_active)
		 VALUES ($1, 'gonly@test.dev', NULL, 'g-sub-123', 'penyewa', 'GOnly', true)`,
		testutil.Table(f.schema, "dblessing_users")), f.tenant); err != nil {
		t.Fatal(err)
	}
	var gid string
	if err := f.admin.QueryRow(f.ctx, fmt.Sprintf(
		`SELECT id::text FROM %s WHERE email='gonly@test.dev'`,
		testutil.Table(f.schema, "dblessing_users"))).Scan(&gid); err != nil {
		t.Fatal(err)
	}
	cred, err := f.provider.Authenticate(f.ctx, f.tenant, "gonly@test.dev")
	if err != nil {
		t.Fatal(err)
	}
	// Inactive, with a dummy bcrypt substituted (timing uniformity):
	// the platform comparison must burn the same CPU as a real
	// wrong-password attempt, so hash must be a valid $2x$ bcrypt
	// that simply never verifies.
	if cred.Active || !strings.HasPrefix(cred.PasswordHash, "$2") {
		t.Fatalf("google-only creds active=%v hash=%q, want inactive+dummy-bcrypt", cred.Active, cred.PasswordHash)
	}
	if _, err := f.provider.Profile(f.ctx, f.tenant, gid); err != nil {
		t.Fatalf("google-only profile should resolve: %v", err)
	}

	// Password-disabled account (has a hash, owner turned password login
	// off): Authenticate reports Active=false so password login is denied
	// uniformly while the row still exists for Google/profile paths.
	id := f.addUser(t, "nopw@test.dev", "sekret123", "penyewa", "NoPw", true)
	if _, err := f.admin.Exec(f.ctx, fmt.Sprintf(
		`UPDATE %s SET password_login_enabled=false WHERE id=$1::uuid`,
		testutil.Table(f.schema, "dblessing_users")), id); err != nil {
		t.Fatal(err)
	}
	cred, err = f.provider.Authenticate(f.ctx, f.tenant, "nopw@test.dev")
	if err != nil {
		t.Fatal(err)
	}
	if cred.Active {
		t.Fatal("password-disabled account returned Active=true")
	}
}

func TestResolveGoogleUser_LinkByEmailAndBySub(t *testing.T) {
	f := setup(t)
	gp, ok := f.provider.(authapi.GoogleProvider)
	if !ok {
		t.Fatal("dblessing provider does not implement GoogleProvider")
	}
	// Google-only penyewa (NULL password, password login disabled):
	// the ONLY shape eligible for email-match auto-linking.
	var id string
	if err := f.admin.QueryRow(f.ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, password_hash, password_login_enabled, role, full_name, is_active)
		 VALUES ($1, 'gonly@test.dev', NULL, false, 'penyewa', 'GOnly', true) RETURNING id::text`,
		testutil.Table(f.schema, "dblessing_users")), f.tenant).Scan(&id); err != nil {
		t.Fatal(err)
	}

	// First resolution: link by verified email.
	u, err := gp.ResolveGoogleUser(f.ctx, f.tenant, "g-sub-9", "GOnly@Test.Dev")
	if err != nil {
		t.Fatal(err)
	}
	if u.ID != id || u.Role != "penyewa" || u.TenantID != f.tenant {
		t.Fatalf("resolved=%+v want id %s penyewa", u, id)
	}
	var sub string
	if err := f.admin.QueryRow(f.ctx, fmt.Sprintf(
		`SELECT google_sub FROM %s WHERE id=$1::uuid`,
		testutil.Table(f.schema, "dblessing_users")), id).Scan(&sub); err != nil {
		t.Fatal(err)
	}
	if sub != "g-sub-9" {
		t.Fatalf("google_sub=%q want g-sub-9", sub)
	}
	var audits int
	if err := f.admin.QueryRow(f.ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM %s WHERE action='auth.google_link' AND entity_id=$1`,
		testutil.Table(f.schema, "dblessing_audit_log")), id).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("link audit rows=%d want 1", audits)
	}

	// Second resolution: by sub with MATCHING email succeeds...
	u, err = gp.ResolveGoogleUser(f.ctx, f.tenant, "g-sub-9", "gonly@test.dev")
	if err != nil || u.ID != id {
		t.Fatalf("by-sub resolve u=%+v err=%v", u, err)
	}
	// ...but by sub with a DIFFERENT email fails closed (reassigned
	// mailbox / corrected email must not follow the sub).
	if _, err := gp.ResolveGoogleUser(f.ctx, f.tenant, "g-sub-9", "anything@test.dev"); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("by-sub email mismatch err=%v want ErrInvalidCredentials", err)
	}
	// Conflict: same email, different sub (already linked to another).
	if _, err := gp.ResolveGoogleUser(f.ctx, f.tenant, "g-other", "gonly@test.dev"); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("conflict err=%v want ErrInvalidCredentials", err)
	}
	// Unknown email: uniform deny, no JIT creation.
	if _, err := gp.ResolveGoogleUser(f.ctx, f.tenant, "g-new", "newbie@test.dev"); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("unknown err=%v want ErrInvalidCredentials", err)
	}
	// Cross-tenant: sub exists but tenant differs.
	if _, err := gp.ResolveGoogleUser(f.ctx, "other-tenant", "g-sub-9", "gonly@test.dev"); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("cross-tenant err=%v want ErrInvalidCredentials", err)
	}
	// Password-capable penyewa is NEVER auto-linked by email alone
	// (account-takeover primitive): only the explicit google-only
	// shape links.
	f.addUser(t, "tenant@test.dev", "sekret123", "penyewa", "Tenant", true)
	if _, err := gp.ResolveGoogleUser(f.ctx, f.tenant, "g-pw", "tenant@test.dev"); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("password-account link err=%v want ErrInvalidCredentials", err)
	}
	// Staff are never auto-linked either.
	f.addUser(t, "staff@test.dev", "sekret123", "pegawai", "Staff", true)
	if _, err := gp.ResolveGoogleUser(f.ctx, f.tenant, "g-staff", "staff@test.dev"); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("staff link err=%v want ErrInvalidCredentials", err)
	}
	// Inactive google-only account cannot link.
	if _, err := f.admin.Exec(f.ctx, fmt.Sprintf(
		`INSERT INTO %s (tenant_id, email, password_hash, password_login_enabled, role, full_name, is_active)
		 VALUES ($1, 'inactive@test.dev', NULL, false, 'penyewa', 'Off', false)`,
		testutil.Table(f.schema, "dblessing_users")), f.tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := gp.ResolveGoogleUser(f.ctx, f.tenant, "g-off", "inactive@test.dev"); !errors.Is(err, authapi.ErrInvalidCredentials) {
		t.Fatalf("inactive err=%v want ErrInvalidCredentials", err)
	}
}
