package authapi

import (
	"bytes"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func configureTestMFA(t *testing.T, a *Auth, requireOwners bool) {
	t.Helper()
	raw := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))
	if err := a.ConfigureMFA(raw, requireOwners); err != nil {
		t.Fatal(err)
	}
}

func doEnrollment(t *testing.T, a *Auth, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-MFA-Enrollment-Token", token)
	}
	rec := httptest.NewRecorder()
	a.Routes().ServeHTTP(rec, req)
	return rec
}

func encodedTOTPCode(t *testing.T, secret string) string {
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.TrimSpace(secret))
	if err != nil {
		t.Fatalf("decode enrollment secret: %v", err)
	}
	return totpCode(raw, time.Now().Unix()/totpPeriod)
}

func bootstrapOwnerMFA(t *testing.T, a *Auth, tenant, email, password string) ([]string, string) {
	t.Helper()
	rec := do(t, a, http.MethodPost, "/login", "",
		`{"tenant_id":"`+tenant+`","email":"`+email+`","password":"`+password+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap login status=%d body=%s", rec.Code, rec.Body.String())
	}
	var challenge struct {
		Required        bool   `json:"mfaEnrollmentRequired"`
		EnrollmentToken string `json:"enrollmentToken"`
		Token           string `json:"token"`
	}
	decode(t, rec, &challenge)
	if !challenge.Required || challenge.EnrollmentToken == "" || challenge.Token != "" {
		t.Fatalf("password login returned a full session or no enrollment capability: %+v", challenge)
	}

	startToken := challenge.EnrollmentToken
	rec = doEnrollment(t, a, http.MethodPost, "/mfa/enroll", startToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("enrollment start status=%d body=%s", rec.Code, rec.Body.String())
	}
	var enrollment struct {
		Secret          string   `json:"secret"`
		EnrollmentToken string   `json:"enrollmentToken"`
		RecoveryCodes   []string `json:"recovery_codes"`
	}
	decode(t, rec, &enrollment)
	if enrollment.Secret == "" || enrollment.EnrollmentToken == "" || len(enrollment.RecoveryCodes) != 8 {
		t.Fatalf("incomplete enrollment response: %+v", enrollment)
	}
	if rec := doEnrollment(t, a, http.MethodPost, "/mfa/enroll", startToken, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed enrollment capability status=%d want 401", rec.Code)
	}

	verifyToken := enrollment.EnrollmentToken
	rec = doEnrollment(t, a, http.MethodPost, "/mfa/verify", verifyToken,
		`{"code":"`+encodedTOTPCode(t, enrollment.Secret)+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("enrollment verify status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doEnrollment(t, a, http.MethodPost, "/mfa/verify", verifyToken,
		`{"code":"`+encodedTOTPCode(t, enrollment.Secret)+`"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed verification capability status=%d want 401", rec.Code)
	}
	return enrollment.RecoveryCodes, enrollment.Secret
}

func TestMFAEnrollmentBootstrapCapability(t *testing.T) {
	a, pool, fake, ctx := setup(t)
	configureTestMFA(t, a, true)
	owner := fake.add("auth-t", "owner@test.dev", "sekret123", "owner", "Owner", true)

	recovery, _ := bootstrapOwnerMFA(t, a, "auth-t", "owner@test.dev", "sekret123")
	if len(recovery) != 8 {
		t.Fatalf("recovery codes = %d, want 8", len(recovery))
	}
	var enabled bool
	var ciphertextLen int
	if err := pool.QueryRow(ctx,
		`SELECT enabled_at IS NOT NULL, octet_length(secret_ciphertext)
		   FROM public.staff_mfa WHERE tenant_id='auth-t' AND user_id=$1`,
		owner.ID).Scan(&enabled, &ciphertextLen); err != nil {
		t.Fatal(err)
	}
	if !enabled || ciphertextLen != mfaCiphertextSize {
		t.Fatalf("stored MFA enabled=%v ciphertext=%d", enabled, ciphertextLen)
	}
	var auditCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM public.auth_audit_log
		  WHERE tenant_id='auth-t' AND result IN ('mfa_enrollment_required','mfa_enrolled')`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 2 {
		t.Fatalf("MFA bootstrap audit rows = %d, want 2", auditCount)
	}
}

func TestMFAEnrollmentVerificationCapabilityBurnsOnFailure(t *testing.T) {
	a, pool, fake, ctx := setup(t)
	configureTestMFA(t, a, true)
	owner := fake.add("auth-t", "owner@test.dev", "sekret123", "owner", "Owner", true)

	rec := do(t, a, http.MethodPost, "/login", "",
		`{"tenant_id":"auth-t","email":"owner@test.dev","password":"sekret123"}`)
	var challenge struct {
		EnrollmentToken string `json:"enrollmentToken"`
	}
	decode(t, rec, &challenge)
	rec = doEnrollment(t, a, http.MethodPost, "/mfa/enroll", challenge.EnrollmentToken, "")
	var enrollment struct {
		Secret          string `json:"secret"`
		EnrollmentToken string `json:"enrollmentToken"`
	}
	decode(t, rec, &enrollment)
	if rec := doEnrollment(t, a, http.MethodPost, "/mfa/verify", enrollment.EnrollmentToken, `{"code":"bad"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid verification code status=%d want 401", rec.Code)
	}
	if rec := doEnrollment(t, a, http.MethodPost, "/mfa/verify", enrollment.EnrollmentToken,
		`{"code":"`+encodedTOTPCode(t, enrollment.Secret)+`"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("burned verification capability status=%d want 401", rec.Code)
	}
	var enabled bool
	if err := pool.QueryRow(ctx,
		`SELECT enabled_at IS NOT NULL FROM public.staff_mfa WHERE tenant_id='auth-t' AND user_id=$1`, owner.ID).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled {
		t.Fatal("failed verification attempt enabled MFA")
	}
}

func TestMFARecentAuthAndStepUpLifecycle(t *testing.T) {
	a, pool, fake, ctx := setup(t)
	if a.RDB == nil {
		t.Skip("TEST_REDIS_URL not set — skipping MFA challenge lifecycle")
	}
	configureTestMFA(t, a, true)
	const tenant, email, password = "auth-t", "owner@test.dev", "sekret123"
	fake.add(tenant, email, password, "owner", "Owner", true)
	recovery, _ := bootstrapOwnerMFA(t, a, tenant, email, password)

	loginChallenge := func() string {
		t.Helper()
		rec := do(t, a, http.MethodPost, "/login", "",
			`{"tenant_id":"`+tenant+`","email":"`+email+`","password":"`+password+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("MFA login status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Required bool   `json:"mfaRequired"`
			Token    string `json:"mfaToken"`
		}
		decode(t, rec, &out)
		if !out.Required || out.Token == "" {
			t.Fatalf("missing MFA challenge: %+v", out)
		}
		return out.Token
	}
	finishChallenge := func(challenge, code string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"mfaToken": challenge, "code": code})
		rec := do(t, a, http.MethodPost, "/login/mfa", "", string(body))
		if rec.Code != http.StatusOK {
			t.Fatalf("MFA challenge status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Token string `json:"token"`
		}
		decode(t, rec, &out)
		if out.Token == "" {
			t.Fatal("MFA login returned no session")
		}
		return out.Token
	}

	// A bad second-factor code is durably audited with the migration-109
	// vocabulary, and the consumed challenge cannot be replayed.
	badBody, _ := json.Marshal(map[string]string{"mfaToken": loginChallenge(), "code": "bad"})
	if rec := do(t, a, http.MethodPost, "/login/mfa", "", string(badBody)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid MFA challenge status=%d want 401", rec.Code)
	}

	// Enrollment already consumed the current TOTP step, so the first login
	// uses a one-time recovery code rather than replaying that step.
	tok := finishChallenge(loginChallenge(), recovery[3])
	if rec := do(t, a, http.MethodGet, "/mfa/status", tok, ""); rec.Code != http.StatusOK {
		t.Fatalf("MFA status status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Staff creation requires both a recent authentication and an MFA step-up.
	if rec := do(t, a, http.MethodPost, "/register", tok,
		`{"email":"new@test.dev","password":"sekret123","full_name":"New"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("register without MFA step-up status=%d want 401", rec.Code)
	}
	if rec := do(t, a, http.MethodPost, "/register", tok,
		`{"email":"new@test.dev","password":"sekret123","full_name":"New","code":"`+recovery[0]+`"}`); rec.Code != http.StatusCreated {
		t.Fatalf("register with MFA step-up status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Activity does not count as recent authentication.
	if _, err := pool.Exec(ctx,
		`UPDATE public.staff_sessions
		    SET created_at = now() - interval '1 hour', last_seen_at = now()
		  WHERE token_hash=$1`, HashToken(tok)); err != nil {
		t.Fatal(err)
	}
	if rec := do(t, a, http.MethodPost, "/mfa/recovery-codes", tok,
		`{"code":"`+recovery[1]+`"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("recovery with stale auth status=%d want 401", rec.Code)
	}

	// A fresh MFA login may use another one-time recovery code.
	tok = finishChallenge(loginChallenge(), recovery[2])
	rec := do(t, a, http.MethodPost, "/mfa/recovery-codes", tok,
		`{"code":"`+recovery[1]+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("recovery status=%d body=%s", rec.Code, rec.Body.String())
	}
	var regenerated struct {
		Codes []string `json:"recovery_codes"`
	}
	decode(t, rec, &regenerated)
	if len(regenerated.Codes) != 8 {
		t.Fatalf("regenerated recovery codes = %d, want 8", len(regenerated.Codes))
	}
	// Owners may disable MFA only when enforcement is off.
	a.requireOwnerMFA = true
	if rec := do(t, a, http.MethodPost, "/mfa/disable", tok,
		`{"code":"`+regenerated.Codes[0]+`"}`); rec.Code != http.StatusConflict {
		t.Fatalf("enforced owner disable status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}
	a.requireOwnerMFA = false
	if rec := do(t, a, http.MethodPost, "/mfa/disable", tok,
		`{"code":"`+regenerated.Codes[0]+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Disable revokes every session, including this one.
	if rec := do(t, a, http.MethodGet, "/mfa/status", tok, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("post-disable old session status=%d body=%s, want 401", rec.Code, rec.Body.String())
	}
	var enabledRows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM public.staff_mfa
		  WHERE tenant_id=$1 AND enabled_at IS NOT NULL`, tenant).Scan(&enabledRows); err != nil {
		t.Fatal(err)
	}
	if enabledRows != 0 {
		t.Fatal("MFA still enabled after disable")
	}
	// A fresh password login no longer requires MFA and issues a new session.
	rec = do(t, a, http.MethodPost, "/login", "",
		`{"tenant_id":"auth-t","email":"owner@test.dev","password":"sekret123"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("post-disable login status=%d body=%s", rec.Code, rec.Body.String())
	}
	var login struct {
		Token string `json:"token"`
	}
	decode(t, rec, &login)
	if login.Token == "" {
		t.Fatal("post-disable login did not issue a session")
	}

	for _, result := range []string{
		"mfa_required", "mfa_invalid", "mfa_enrolled", "step_up_required",
		"recovery_codes_regenerated", "mfa_disabled",
	} {
		var count int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM public.auth_audit_log
			  WHERE tenant_id=$1 AND result=$2`, tenant, result).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			t.Errorf("missing durable auth audit result %q", result)
		}
	}
}
