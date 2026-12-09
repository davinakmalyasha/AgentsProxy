package intake

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIdempotencyKeyAcceptsStandardAndLegacyHeaders(t *testing.T) {
	request := func(set func(*http.Request)) string {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/orders", nil)
		if set != nil {
			set(req)
		}
		return idempotencyKey(req)
	}

	if got := request(func(r *http.Request) {
		r.Header.Set("Idempotency-Key", "standard-key")
		r.Header.Set("X-Idempotency-Key", "legacy-key")
	}); got != "standard-key" {
		t.Fatalf("standard header should win, got %q", got)
	}

	if got := request(func(r *http.Request) {
		r.Header.Set("X-Idempotency-Key", "legacy-key")
	}); got != "legacy-key" {
		t.Fatalf("legacy header fallback = %q, want legacy-key", got)
	}

	if got := request(func(r *http.Request) {
		r.Header.Set("Idempotency-Key", "  spaced-key  ")
	}); got != "spaced-key" {
		t.Fatalf("trimmed standard header = %q, want spaced-key", got)
	}

	if got := request(nil); got != "" {
		t.Fatalf("missing header = %q, want empty", got)
	}
}

func TestValidIdempotencyKeyBounds(t *testing.T) {
	cases := []struct {
		key  string
		want bool
	}{
		{"short", false},
		{"1234567", false},
		{"12345678", true},
		{strings.Repeat("a", 128), true},
		{strings.Repeat("a", 129), false},
		{"  12345678  ", true},
		{"", false},
	}
	for _, tc := range cases {
		if got := validIdempotencyKey(tc.key); got != tc.want {
			t.Errorf("validIdempotencyKey(%q)=%v want %v", tc.key, got, tc.want)
		}
	}
}

func TestIsBotTrap(t *testing.T) {
	now := int64(1_700_000_000_000)
	ptr := func(v int64) *int64 { return &v }
	cases := []struct {
		name   string
		req    CreateLeadRequest
		bot    bool
		reason string
	}{
		{"honeypot filled", CreateLeadRequest{Website: "https://spam.example"}, true, "honeypot"},
		{"honeypot wins over slow timing", CreateLeadRequest{Website: "x", StartedAt: ptr(now - 60_000)}, true, "honeypot"},
		{"instant submit", CreateLeadRequest{StartedAt: ptr(now - 1000)}, true, "too_fast"},
		{"just under threshold", CreateLeadRequest{StartedAt: ptr(now - 1499)}, true, "too_fast"},
		{"at threshold passes", CreateLeadRequest{StartedAt: ptr(now - 1500)}, false, ""},
		{"human-paced submit", CreateLeadRequest{StartedAt: ptr(now - 60_000)}, false, ""},
		{"no startedAt", CreateLeadRequest{}, false, ""},
		{"zero startedAt", CreateLeadRequest{StartedAt: ptr(0)}, false, ""},
		{"near future within skew window", CreateLeadRequest{StartedAt: ptr(now + 60_000)}, true, "too_fast"},
		{"exactly 5min future still trapped", CreateLeadRequest{StartedAt: ptr(now + 5*60*1000)}, true, "too_fast"},
		{"far future ignored (clock skew)", CreateLeadRequest{StartedAt: ptr(now + 5*60*1000 + 1)}, false, ""},
		{"far future hour ignored", CreateLeadRequest{StartedAt: ptr(now + 3_600_000)}, false, ""},
	}
	for _, tc := range cases {
		bot, reason := isBotTrap(tc.req, now)
		if bot != tc.bot || reason != tc.reason {
			t.Errorf("%s: isBotTrap=%v/%q want %v/%q", tc.name, bot, reason, tc.bot, tc.reason)
		}
	}
}

// The handler tests below use a nil store: every path exercised returns
// before the store (bot trap fake success, key/token validation, and
// Turnstile verdicts), so reaching the store would panic and fail loudly.

func leadHandlerRequest(t *testing.T, req CreateLeadRequest, idemKey string) (*httptest.ResponseRecorder, *http.Request) {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/leads", strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	if idemKey != "" {
		r.Header.Set("Idempotency-Key", idemKey)
	}
	return httptest.NewRecorder(), r
}

func validLeadReq() CreateLeadRequest {
	started := time.Now().Add(-10 * time.Second).UnixMilli()
	return CreateLeadRequest{
		Name: "Davin", Whatsapp: "+6281234567890", StartedAt: &started,
	}
}

func TestCreateLead_BotTrapFakeSuccess(t *testing.T) {
	h := NewHandler(nil, nil, slog.Default())

	req := validLeadReq()
	req.Website = "https://spam.example"
	rec, r := leadHandlerRequest(t, req, "valid-key-0001")
	h.createLead(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("honeypot status=%d want 201, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"id":0`) || !strings.Contains(rec.Body.String(), `"whatsapp":"+6281234567890"`) {
		t.Fatalf("honeypot fake success must echo minimal lead, body=%s", rec.Body.String())
	}

	fast := validLeadReq()
	now := time.Now().UnixMilli()
	fast.StartedAt = &now
	rec, r = leadHandlerRequest(t, fast, "valid-key-0002")
	h.createLead(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("too_fast status=%d want 201 fake success, body=%s", rec.Code, rec.Body.String())
	}
}

func TestCreateLead_InvalidIdempotencyKey(t *testing.T) {
	h := NewHandler(nil, nil, slog.Default())
	rec, r := leadHandlerRequest(t, validLeadReq(), "short")
	h.createLead(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"idempotencyKey"`) {
		t.Fatalf("expected idempotencyKey field error, body=%s", rec.Body.String())
	}
}

func turnstileTestServer(t *testing.T, body string, captured *map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if captured != nil {
			*captured = map[string]string{
				"secret":    r.Form.Get("secret"),
				"response":  r.Form.Get("response"),
				"remoteip":  r.Form.Get("remoteip"),
				"mediaType": r.Header.Get("Content-Type"),
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestVerifyTurnstileAt_ParsingAndEndpointOverride(t *testing.T) {
	ctx := context.Background()

	var captured map[string]string
	srv := turnstileTestServer(t, `{"success":true,"action":"lead"}`, &captured)
	h := NewHandler(nil, nil, slog.Default())
	h.turnstileEndpoint = srv.URL
	res, err := h.verifyTurnstile(ctx, "test-secret", "tok-1", "203.0.113.7")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Success || res.Action != "lead" {
		t.Fatalf("parsed=%+v want success/action lead", res)
	}
	if captured["secret"] != "test-secret" || captured["response"] != "tok-1" || captured["remoteip"] != "203.0.113.7" {
		t.Fatalf("form=%v want secret/response/remoteip forwarded", captured)
	}
	if !strings.HasPrefix(captured["mediaType"], "application/x-www-form-urlencoded") {
		t.Fatalf("content-type=%q want form encoded", captured["mediaType"])
	}

	failSrv := turnstileTestServer(t, `{"success":false,"error-codes":["invalid-input-response"]}`, nil)
	res, err = verifyTurnstileAt(ctx, failSrv.URL, "s", "bad", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Success || len(res.ErrorCodes) != 1 || res.ErrorCodes[0] != "invalid-input-response" {
		t.Fatalf("parsed failure=%+v want success=false with error-codes", res)
	}

	otherSrv := turnstileTestServer(t, `{"success":true,"action":"checkout"}`, nil)
	res, err = verifyTurnstileAt(ctx, otherSrv.URL, "s", "tok", "")
	if err != nil || res.Action != "checkout" {
		t.Fatalf("action parse=%+v err=%v want checkout", res, err)
	}

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	if _, err := verifyTurnstileAt(ctx, errSrv.URL, "s", "tok", ""); err == nil {
		t.Fatal("non-200 siteverify must be a transport error")
	}

	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	if _, err := verifyTurnstileAt(ctx, deadURL, "s", "tok", ""); err == nil {
		t.Fatal("unreachable siteverify must be a transport error")
	}
}

func TestCreateLead_TurnstileOutcomes(t *testing.T) {
	newHandlerWithServer := func(t *testing.T, body string) *Handler {
		t.Helper()
		h := NewHandler(nil, nil, slog.Default()).WithTurnstileSecret("test-secret")
		if body != "" {
			h.turnstileEndpoint = turnstileTestServer(t, body, nil).URL
		}
		return h
	}
	withToken := func() CreateLeadRequest {
		req := validLeadReq()
		req.TurnstileToken = "tok-1"
		return req
	}

	// Missing token -> 400 field error, siteverify never consulted.
	h := newHandlerWithServer(t, "")
	rec, r := leadHandlerRequest(t, validLeadReq(), "valid-key-0010")
	h.createLead(rec, r)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"turnstileToken"`) {
		t.Fatalf("missing token=%d body=%s want 400 turnstileToken", rec.Code, rec.Body.String())
	}

	// success=false -> 403.
	h = newHandlerWithServer(t, `{"success":false,"error-codes":["invalid-input-response"]}`)
	rec, r = leadHandlerRequest(t, withToken(), "valid-key-0011")
	h.createLead(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("failed verify=%d want 403, body=%s", rec.Code, rec.Body.String())
	}

	// Wrong action -> 403.
	h = newHandlerWithServer(t, `{"success":true,"action":"checkout"}`)
	rec, r = leadHandlerRequest(t, withToken(), "valid-key-0012")
	h.createLead(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong action=%d want 403, body=%s", rec.Code, rec.Body.String())
	}

	// Transport error -> 503 (fail closed).
	h = NewHandler(nil, nil, slog.Default()).WithTurnstileSecret("test-secret")
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	h.turnstileEndpoint = deadURL
	rec, r = leadHandlerRequest(t, withToken(), "valid-key-0013")
	h.createLead(rec, r)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("transport error=%d want 503, body=%s", rec.Code, rec.Body.String())
	}
}
