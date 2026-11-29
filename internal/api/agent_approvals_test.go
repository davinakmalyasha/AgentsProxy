package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/db"
	"github.com/davinakmalyasha/agents-proxy/internal/testsafety"
)

type approvalHTTPProvider struct {
	users  map[string]authapi.User
	hashes map[string]string
}

func newApprovalHTTPProvider() *approvalHTTPProvider {
	return &approvalHTTPProvider{users: map[string]authapi.User{}, hashes: map[string]string{}}
}

func approvalHTTPKey(tenant, id string) string { return tenant + "\x00" + id }

func (p *approvalHTTPProvider) add(tenant, id, email, role string) {
	u := authapi.User{ID: id, TenantID: tenant, Email: email, Role: role, FullName: email}
	p.users[approvalHTTPKey(tenant, id)] = u
	p.hashes[approvalHTTPKey(tenant, id)] = "unused"
}

func (p *approvalHTTPProvider) Authenticate(_ context.Context, tenant, email string) (authapi.Credentials, error) {
	for key, u := range p.users {
		if u.TenantID == tenant && u.Email == email {
			return authapi.Credentials{User: u, PasswordHash: p.hashes[key], Active: true}, nil
		}
	}
	return authapi.Credentials{}, authapi.ErrInvalidCredentials
}

func (p *approvalHTTPProvider) Profile(_ context.Context, tenant, id string) (authapi.User, error) {
	u, ok := p.users[approvalHTTPKey(tenant, id)]
	if !ok {
		return authapi.User{}, authapi.ErrInvalidCredentials
	}
	return u, nil
}

func (p *approvalHTTPProvider) Register(_ context.Context, tenant string, in authapi.RegisterInput) (authapi.User, error) {
	return authapi.User{}, authapi.ErrInvalidRole
}

func (p *approvalHTTPProvider) setHash(tenant, id, hash string) {
	p.hashes[approvalHTTPKey(tenant, id)] = hash
}

func TestApprovalHTTPTenantLifecycle(t *testing.T) {
	testsafety.RequireLocal(t)
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	pool, err := db.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}

	const (
		tenantA = "approval-http-a"
		tenantB = "approval-http-b"
		ownerA  = "22222222-2222-2222-2222-222222222222"
		ownerB  = "33333333-3333-3333-3333-333333333333"
		staffA  = "44444444-4444-4444-4444-444444444444"
	)
	cleanup := func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		_, _ = pool.Exec(cctx, `DELETE FROM public.agent_tool_approvals WHERE tenant_id IN ($1,$2)`, tenantA, tenantB)
		_, _ = pool.Exec(cctx, `DELETE FROM public.auth_audit_log WHERE tenant_id IN ($1,$2)`, tenantA, tenantB)
		_, _ = pool.Exec(cctx, `DELETE FROM public.clients WHERE tenant_id IN ($1,$2)`, tenantA, tenantB)
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.clients (name,tenant_id,token_hash,monthly_quota_tokens,status,db_schema)
		 VALUES ('approval HTTP A',$1,'approval-http-a-hash',1000000,'active','public'),
		        ('approval HTTP B',$2,'approval-http-b-hash',1000000,'active','public')`, tenantA, tenantB); err != nil {
		t.Fatal(err)
	}

	provider := newApprovalHTTPProvider()
	provider.add(tenantA, ownerA, "owner-a@test.dev", "owner")
	provider.add(tenantB, ownerB, "owner-b@test.dev", "owner")
	provider.add(tenantA, staffA, "staff-a@test.dev", "pegawai")
	passwordHash, err := authapi.HashPassword("sekret123")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{ownerA, ownerB, staffA} {
		provider.setHash(tenantA, id, passwordHash)
		provider.setHash(tenantB, id, passwordHash)
	}
	a := authapi.New(pool, nil, pool)
	a.LoginRatePerMinute = 100000
	a.LoginLockoutFailures = 100000
	a.RegisterProvider(tenantA, provider)
	a.RegisterProvider(tenantB, provider)

	login := func(tenant, email string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"tenant_id": tenant, "email": email, "password": "sekret123"})
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		a.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("login status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&out); err != nil || out.Token == "" {
			t.Fatalf("login token err=%v body=%s", err, rec.Body.String())
		}
		return out.Token
	}
	ownerAToken := login(tenantA, "owner-a@test.dev")
	ownerBToken := login(tenantB, "owner-b@test.dev")
	staffAToken := login(tenantA, "staff-a@test.dev")

	create := func(tenant, user, session string) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx,
			`SELECT private.agent_approval_create($1,$2,$3,'topup_member',$4::jsonb,$5,interval '5 minutes')::text`,
			tenant, user, session,
			`{"member_id":"member-a","amount":100}`,
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa").Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	idA := create(tenantA, ownerA, "session-http-a")
	idB := create(tenantB, ownerB, "session-http-b")

	h := &AgentChat{Pool: pool, PlatformPool: pool, Auth: a}
	router := chi.NewRouter()
	router.Get("/approvals", h.Approvals)
	router.Post("/approvals/{id}", h.DecideApproval)
	request := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		if token != "" {
			req.Header.Set("X-Session-Token", token)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	rec := request(http.MethodGet, "/approvals", ownerAToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listed struct {
		Approvals []struct {
			ID     string          `json:"id"`
			Args   json.RawMessage `json:"args"`
			Status string          `json:"status"`
		} `json:"approvals"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Approvals) != 1 || listed.Approvals[0].ID != idA {
		t.Fatalf("tenant A list=%+v, want only %s", listed.Approvals, idA)
	}
	if bytes.Contains(listed.Approvals[0].Args, []byte("approval_id")) {
		t.Fatalf("approval metadata leaked into business args: %s", listed.Approvals[0].Args)
	}
	if rec := request(http.MethodGet, "/approvals", staffAToken, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("staff list status=%d want 401", rec.Code)
	}
	if rec := request(http.MethodGet, "/approvals", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous list status=%d want 401", rec.Code)
	}

	// Owner A cannot decide tenant B's capability even with its valid UUID.
	if rec := request(http.MethodPost, "/approvals/"+idB, ownerAToken, `{"decision":"approved"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant decide status=%d want 404", rec.Code)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.agent_tool_approvals WHERE id=$1::uuid`, idB).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("cross-tenant decision changed row: status=%q err=%v", status, err)
	}

	if rec := request(http.MethodPost, "/approvals/"+idA, ownerAToken, `{"decision":"approved"}`); rec.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := request(http.MethodPost, "/approvals/"+idA, ownerAToken, `{"decision":"approved"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("second decide status=%d want 404", rec.Code)
	}
	if rec := request(http.MethodPost, "/approvals/not-a-uuid", ownerAToken, `{"decision":"approved"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid id status=%d want 400", rec.Code)
	}
	if rec := request(http.MethodPost, "/approvals/"+idA, ownerAToken, `{"decision":"maybe"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid decision status=%d want 400", rec.Code)
	}

	// The sibling owner's independent lifecycle still works.
	if rec := request(http.MethodPost, "/approvals/"+idB, ownerBToken, `{"decision":"denied"}`); rec.Code != http.StatusOK {
		t.Fatalf("tenant B deny status=%d body=%s", rec.Code, rec.Body.String())
	}
}
