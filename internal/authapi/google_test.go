package authapi

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

type stubGoogleVerifier struct {
	claims GoogleClaims
	err    error
}

func (s stubGoogleVerifier) Verify(_ context.Context, _, _ string) (GoogleClaims, error) {
	return s.claims, s.err
}

// plainProvider implements Provider without GoogleProvider.
type plainProvider struct{ inner *fakeProvider }

func (p plainProvider) Authenticate(ctx context.Context, tenantID, email string) (Credentials, error) {
	return p.inner.Authenticate(ctx, tenantID, email)
}
func (p plainProvider) Profile(ctx context.Context, tenantID, userID string) (User, error) {
	return p.inner.Profile(ctx, tenantID, userID)
}
func (p plainProvider) Register(ctx context.Context, tenantID string, in RegisterInput) (User, error) {
	return p.inner.Register(ctx, tenantID, in)
}

func TestGoogleLogin_NotConfigured503(t *testing.T) {
	a, _, fake, _ := setup(t)
	fake.add("auth-t", "owner@test.dev", "sekret123", "owner", "Owner", true)
	rec := do(t, a, http.MethodPost, "/google", "",
		`{"tenant_id":"auth-t","id_token":"whatever"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503 body=%s", rec.Code, rec.Body.String())
	}
}

func TestGoogleLogin_SuccessAndLinking(t *testing.T) {
	a, _, fake, _ := setup(t)
	user := fake.add("auth-t", "staff@test.dev", "sekret123", "pegawai", "Staff", true)
	a.ConfigureGoogle("test-client", stubGoogleVerifier{claims: GoogleClaims{
		Subject: "g-sub-1", Email: "staff@test.dev", EmailVerified: true,
	}})

	rec := do(t, a, http.MethodPost, "/google", "",
		`{"tenant_id":"auth-t","id_token":"good-token"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token string `json:"token"`
		User  User   `json:"user"`
	}
	decode(t, rec, &out)
	if out.Token == "" || out.User.ID != user.ID || out.User.Role != "pegawai" {
		t.Fatalf("login out=%+v", out)
	}
	// The returned session actually resolves.
	me := do(t, a, http.MethodGet, "/me", out.Token, "")
	if me.Code != http.StatusOK {
		t.Fatalf("/me status=%d body=%s", me.Code, me.Body.String())
	}
	// Second login resolves by sub (linked above).
	rec = do(t, a, http.MethodPost, "/google", "",
		`{"tenant_id":"auth-t","id_token":"good-token"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("second login status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGoogleLogin_UniformFailures(t *testing.T) {
	cases := []struct {
		name   string
		claims GoogleClaims
		err    error
	}{
		{"unknown email", GoogleClaims{Subject: "g-x", Email: "nobody@test.dev", EmailVerified: true}, nil},
		{"unverified email", GoogleClaims{Subject: "g-1", Email: "staff@test.dev", EmailVerified: false}, nil},
		{"verifier error", GoogleClaims{}, errors.New("bad signature")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _, fake, _ := setup(t)
			fake.add("auth-t", "staff@test.dev", "sekret123", "pegawai", "Staff", true)
			a.ConfigureGoogle("test-client", stubGoogleVerifier{claims: tc.claims, err: tc.err})
			rec := do(t, a, http.MethodPost, "/google", "",
				`{"tenant_id":"auth-t","id_token":"tok"}`)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status=%d want 401 body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestGoogleLogin_ProviderWithoutGoogleSupport401(t *testing.T) {
	_, pool, fake, _ := setup(t)
	fake.add("auth-t", "staff@test.dev", "sekret123", "pegawai", "Staff", true)
	a2 := New(pool, nil, pool)
	a2.RegisterProvider("auth-t", plainProvider{inner: fake})
	a2.ConfigureGoogle("test-client", stubGoogleVerifier{claims: GoogleClaims{
		Subject: "g-1", Email: "staff@test.dev", EmailVerified: true,
	}})
	rec := do(t, a2, http.MethodPost, "/google", "",
		`{"tenant_id":"auth-t","id_token":"tok"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want 401 body=%s", rec.Code, rec.Body.String())
	}
}
