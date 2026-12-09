package agent

// REST /agent/email/send idempotency+cap tests: the handler shares the
// emailledger contract with MCP email_send, driven here by a scripted
// fake ledger (branch coverage) — the ledger semantics themselves are
// covered by emailledger's PG test and the MCP in-memory integration
// tests.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agencyauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/emailledger"
)

type fakeEmailLedger struct {
	outcomes   []emailledger.Reservation
	reserveErr error
	reserves   []emailledger.Request
	marks      []string
}

func (f *fakeEmailLedger) Reserve(_ context.Context, req emailledger.Request) (emailledger.Reservation, error) {
	f.reserves = append(f.reserves, req)
	if f.reserveErr != nil {
		return emailledger.Reservation{}, f.reserveErr
	}
	if len(f.outcomes) > 0 {
		out := f.outcomes[0]
		f.outcomes = f.outcomes[1:]
		return out, nil
	}
	return emailledger.Reservation{Outcome: emailledger.OutcomeReserved, ID: 1}, nil
}

func (f *fakeEmailLedger) Mark(_ context.Context, id int64, status string) error {
	f.marks = append(f.marks, fmt.Sprintf("%d:%s", id, status))
	return nil
}

type emailStubNotifier struct {
	calls int
	err   error
}

func (s *emailStubNotifier) SendEmail(_ context.Context, _, _, _ string) error {
	s.calls++
	return s.err
}

type emailEnvelope struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Data    map[string]any  `json:"data"`
	Error   json.RawMessage `json:"error"`
}

func serveEmail(t *testing.T, h *Handler, idemKey string) (int, emailEnvelope) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/agent/email/send",
		strings.NewReader(`{"to":"client@example.com","subject":"Progress","html":"<p>hi</p>"}`))
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	req = req.WithContext(agencyauth.WithActor(req.Context(), agencyauth.Actor{
		Type: "agent", APIKeyID: "key-1", Scopes: []string{"comms:send"},
	}))
	rec := httptest.NewRecorder()
	h.EmailSend(rec, req)
	var env emailEnvelope
	if err := json.NewDecoder(rec.Body).Decode(&env); err != nil {
		t.Fatalf("decode envelope: %v (body=%q)", err, rec.Body.String())
	}
	return rec.Code, env
}

func newEmailTestHandler(notifier Notifier, ledger emailledger.Ledger, dailyCap int) *Handler {
	h := NewHandler(nil, nil, slog.Default(), notifier)
	h.ledger = ledger
	h.emailDailyCap = dailyCap
	return h
}

func TestEmailSendREST_Outcomes(t *testing.T) {
	cases := []struct {
		name       string
		outcome    emailledger.Reservation
		wantStatus int
		wantCalls  int
		wantDup    bool
		wantMsg    string
	}{
		{name: "duplicate replays without sending", outcome: emailledger.Reservation{Outcome: emailledger.OutcomeDuplicate, ID: 5, Recipient: "client@example.com"}, wantStatus: 200, wantCalls: 0, wantDup: true},
		{name: "conflict is 409", outcome: emailledger.Reservation{Outcome: emailledger.OutcomeConflict, ID: 5}, wantStatus: 409, wantCalls: 0, wantMsg: "conflict"},
		{name: "in progress is 409", outcome: emailledger.Reservation{Outcome: emailledger.OutcomeInProgress, ID: 5}, wantStatus: 409, wantCalls: 0, wantMsg: "send in progress"},
		{name: "cap is 429", outcome: emailledger.Reservation{Outcome: emailledger.OutcomeCapExceeded}, wantStatus: 429, wantCalls: 0, wantMsg: "daily email limit"},
		{name: "reserved sends and marks sent", outcome: emailledger.Reservation{Outcome: emailledger.OutcomeReserved, ID: 9}, wantStatus: 200, wantCalls: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			notifier := &emailStubNotifier{}
			ledger := &fakeEmailLedger{outcomes: []emailledger.Reservation{tc.outcome}}
			h := newEmailTestHandler(notifier, ledger, 7)

			code, env := serveEmail(t, h, "rest-key-00001")
			if code != tc.wantStatus {
				t.Fatalf("status=%d want %d (env=%+v)", code, tc.wantStatus, env)
			}
			if notifier.calls != tc.wantCalls {
				t.Fatalf("notifier calls=%d want %d", notifier.calls, tc.wantCalls)
			}
			if len(ledger.reserves) != 1 {
				t.Fatalf("reserves=%d want 1", len(ledger.reserves))
			}
			got := ledger.reserves[0]
			if got.APIKeyID != "key-1" || got.DailyCap != 7 {
				t.Errorf("reserve apiKeyID=%q cap=%d want key-1/7", got.APIKeyID, got.DailyCap)
			}
			if got.KeyHash != emailledger.KeyHash("rest-key-00001") {
				t.Errorf("reserve keyHash must be sha256 of the header key")
			}
			if got.PayloadHash != emailledger.PayloadHash("client@example.com", "Progress", "<p>hi</p>") {
				t.Errorf("reserve payloadHash mismatch")
			}
			if tc.wantDup && env.Data["duplicate"] != true {
				t.Errorf("duplicate response data=%v want duplicate:true", env.Data)
			}
			if tc.wantMsg != "" && !strings.Contains(env.Message, tc.wantMsg) {
				t.Errorf("message=%q want substring %q", env.Message, tc.wantMsg)
			}
			if tc.outcome.Outcome == emailledger.OutcomeReserved {
				if len(ledger.marks) != 1 || !strings.HasSuffix(ledger.marks[0], ":sent") {
					t.Errorf("marks=%v want one sent mark", ledger.marks)
				}
			}
		})
	}
}

func TestEmailSendREST_FailedSendMarksFailed(t *testing.T) {
	notifier := &emailStubNotifier{err: errors.New("resend down")}
	ledger := &fakeEmailLedger{outcomes: []emailledger.Reservation{{Outcome: emailledger.OutcomeReserved, ID: 9}}}
	h := newEmailTestHandler(notifier, ledger, 0)

	code, _ := serveEmail(t, h, "rest-key-00001")
	if code != http.StatusBadGateway {
		t.Fatalf("status=%d want 502", code)
	}
	if len(ledger.marks) != 1 || !strings.HasSuffix(ledger.marks[0], ":failed") {
		t.Fatalf("marks=%v want one failed mark", ledger.marks)
	}
}

func TestEmailSendREST_InvalidKeyAndLegacyPaths(t *testing.T) {
	notifier := &emailStubNotifier{}
	ledger := &fakeEmailLedger{}
	h := newEmailTestHandler(notifier, ledger, 0)

	// Too-short header key: rejected before reserve/send.
	code, _ := serveEmail(t, h, "short")
	if code != http.StatusBadRequest {
		t.Fatalf("short key status=%d want 400", code)
	}
	if notifier.calls != 0 || len(ledger.reserves) != 0 {
		t.Fatalf("short key sent/reserved: calls=%d reserves=%d", notifier.calls, len(ledger.reserves))
	}

	// No header: legacy send, ledger-recorded under a random key hash.
	code, env := serveEmail(t, h, "")
	if code != 200 || env.Data["accepted"] != true {
		t.Fatalf("no-key status=%d env=%+v want plain accepted", code, env)
	}
	if notifier.calls != 1 || len(ledger.reserves) != 1 {
		t.Fatalf("no-key calls=%d reserves=%d want 1/1", notifier.calls, len(ledger.reserves))
	}
	if len(ledger.reserves[0].KeyHash) != 64 {
		t.Errorf("no-key reserve must use a random 64-hex key hash, got %q", ledger.reserves[0].KeyHash)
	}

	// No ledger at all (no-DB): legacy direct send still works.
	h2 := NewHandler(nil, nil, slog.Default(), notifier)
	code, _ = serveEmail(t, h2, "")
	if code != 200 {
		t.Fatalf("ledgerless status=%d want 200", code)
	}
	if notifier.calls != 2 {
		t.Fatalf("ledgerless calls=%d want 2 total", notifier.calls)
	}
}

func TestEmailSendREST_ReserveErrorIsInternal(t *testing.T) {
	notifier := &emailStubNotifier{}
	ledger := &fakeEmailLedger{reserveErr: errors.New("db down")}
	h := newEmailTestHandler(notifier, ledger, 0)
	code, _ := serveEmail(t, h, "rest-key-00001")
	if code != http.StatusInternalServerError {
		t.Fatalf("reserve error status=%d want 500", code)
	}
	if notifier.calls != 0 {
		t.Fatalf("reserve error still sent: calls=%d", notifier.calls)
	}
}
