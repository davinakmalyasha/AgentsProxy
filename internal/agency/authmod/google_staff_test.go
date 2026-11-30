package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	platformauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/db"
)

// googleStaffTestDB returns a migrated agency database, skipping when no
// test DSN is configured (same convention as the admin store tests).
func googleStaffTestDB(t *testing.T) (*db.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping Google staff integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	pool, err := db.NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.MigrateAll(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool, ctx
}

func googleStaffHandler(pool *db.Pool, signupEnabled bool) *Handler {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewHandler(NewStore(pool), pool, logger,
		strings.Repeat("s", 32), time.Hour, false,
		"development", "test-google-client-id", "http://localhost:3000", nil, signupEnabled)
}

func seedStaffUser(t *testing.T, ctx context.Context, pool *db.Pool, username, email, role string) {
	t.Helper()
	hash, err := platformauth.HashPassword("Password123")
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO users (username, email, password_hash, role)
		VALUES ($1,$2,$3,$4)
		ON CONFLICT (email) DO UPDATE SET username = EXCLUDED.username, role = EXCLUDED.role`,
		username, email, hash, role)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = pool.Exec(cctx, `DELETE FROM login_otps WHERE user_id IN (SELECT id FROM users WHERE email = $1)`, email)
		_, _ = pool.Exec(cctx, `DELETE FROM users WHERE email = $1`, email)
	})
}

func callGoogle(t *testing.T, h *Handler, idToken string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"idToken": idToken})
	req := httptest.NewRequest(http.MethodPost, "/auth/google", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	h.google(rec, req)
	return rec
}

func decodeGoogleBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode google response: %v (%s)", err, rec.Body.String())
	}
	return out
}

// TestGoogleStaffLogin covers the staff Google door: a verified Google email
// that already belongs to a staff row links the subject and follows the
// password-login second step per role (OTP for SUPERADMIN, session for
// EDITOR). Google never creates staff and unknown emails still need signup.
func TestGoogleStaffLogin(t *testing.T) {
	pool, ctx := googleStaffTestDB(t)
	h := googleStaffHandler(pool, true)

	orig := GoogleVerifier
	t.Cleanup(func() { GoogleVerifier = orig })
	GoogleVerifier = func(_ context.Context, idToken, _ string) (*GoogleClaims, error) {
		switch idToken {
		case "tok-superadmin":
			return &GoogleClaims{Subject: "google-sub-super", Email: "boss@example.com", EmailVerified: true, Name: "Boss"}, nil
		case "tok-editor":
			return &GoogleClaims{Subject: "google-sub-editor", Email: "ed@example.com", EmailVerified: true, Name: "Ed"}, nil
		case "tok-unverified":
			return &GoogleClaims{Subject: "google-sub-x", Email: "x@example.com", EmailVerified: false, Name: "X"}, nil
		default:
			return &GoogleClaims{Subject: "google-sub-new", Email: "newclient@example.com", EmailVerified: true, Name: "New"}, nil
		}
	}

	seedStaffUser(t, ctx, pool, "boss", "boss@example.com", "SUPERADMIN")
	seedStaffUser(t, ctx, pool, "ed", "ed@example.com", "EDITOR")

	// SUPERADMIN first Google sign-in: links the subject, returns an OTP
	// challenge like the password flow instead of a session.
	rec := callGoogle(t, h, "tok-superadmin")
	if rec.Code != http.StatusOK {
		t.Fatalf("superadmin google status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := decodeGoogleBody(t, rec)["data"].(map[string]any)
	if data["otpRequired"] != true || data["otpToken"] == "" {
		t.Fatalf("superadmin google must return an OTP challenge, got %v", data)
	}
	var sub string
	if err := pool.QueryRow(ctx, `SELECT google_sub FROM users WHERE email='boss@example.com'`).Scan(&sub); err != nil || sub != "google-sub-super" {
		t.Fatalf("superadmin google_sub not linked: %q err=%v", sub, err)
	}

	// Second sign-in via the linked subject: still OTP, still no session.
	rec2 := callGoogle(t, h, "tok-superadmin")
	if rec2.Code != http.StatusOK {
		t.Fatalf("superadmin relogin status=%d", rec2.Code)
	}
	if len(rec2.Result().Cookies()) != 0 {
		t.Fatal("superadmin Google login must not issue a session before OTP")
	}

	// EDITOR: direct session, mirroring the password flow.
	rec3 := callGoogle(t, h, "tok-editor")
	if rec3.Code != http.StatusOK {
		t.Fatalf("editor google status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	var hasSession bool
	for _, c := range rec3.Result().Cookies() {
		if c.Name == "token" && c.Value != "" {
			hasSession = true
		}
	}
	if !hasSession {
		t.Fatal("editor Google login must issue a session cookie")
	}

	// Unverified Google email fails closed.
	if rec := callGoogle(t, h, "tok-unverified"); rec.Code != http.StatusBadRequest {
		t.Fatalf("unverified google status=%d want 400", rec.Code)
	}

	// Unknown email with signup disabled still fails closed.
	hClosed := googleStaffHandler(pool, false)
	if rec := callGoogle(t, hClosed, "tok-unknown"); rec.Code != http.StatusForbidden {
		t.Fatalf("unknown+signup-off status=%d want 403", rec.Code)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = pool.Exec(cctx, `DELETE FROM login_otps WHERE user_id IN (SELECT id FROM users WHERE email = 'newclient@example.com')`)
		_, _ = pool.Exec(cctx, `DELETE FROM users WHERE email = 'newclient@example.com'`)
	})
}
