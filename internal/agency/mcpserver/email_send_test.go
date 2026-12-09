package mcpserver

// Email idempotency + daily-cap integration tests over the in-memory
// MCP harness (connectMCP): a shared in-memory ledger implementing the
// same Reserve/Mark contract as the Postgres ledger, plus a counting
// notifier. The PG implementation itself is covered by the DB-backed
// test in emailledger (skipped without TEST_DATABASE_URL).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	agencyauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/emailledger"
)

// --- in-memory ledger (test double, same semantics as emailledger.PG) ---

type memEmailRow struct {
	id          int64
	payloadHash string
	recipient   string
	status      string
	createdAt   time.Time
}

type memoryEmailLedger struct {
	mu     sync.Mutex
	rows   map[string]*memEmailRow // apiKeyID + "\x00" + keyHash
	byID   map[int64]*memEmailRow
	nextID int64
	now    func() time.Time
}

func newMemoryEmailLedger() *memoryEmailLedger {
	return &memoryEmailLedger{
		rows: map[string]*memEmailRow{},
		byID: map[int64]*memEmailRow{},
		now:  time.Now,
	}
}

func (m *memoryEmailLedger) Reserve(_ context.Context, req emailledger.Request) (emailledger.Reservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	key := req.APIKeyID + "\x00" + req.KeyHash
	if row, ok := m.rows[key]; ok {
		switch {
		case row.status == emailledger.StatusSent:
			if row.payloadHash == req.PayloadHash {
				return emailledger.Reservation{Outcome: emailledger.OutcomeDuplicate, ID: row.id, Recipient: row.recipient}, nil
			}
			return emailledger.Reservation{Outcome: emailledger.OutcomeConflict, ID: row.id}, nil
		case row.status == emailledger.StatusPending && now.Sub(row.createdAt) < 2*time.Minute:
			if row.payloadHash != req.PayloadHash {
				return emailledger.Reservation{Outcome: emailledger.OutcomeConflict, ID: row.id}, nil
			}
			return emailledger.Reservation{Outcome: emailledger.OutcomeInProgress, ID: row.id}, nil
		}
		// failed or stale pending: reclaimable
		if m.capExceededLocked(req, now) {
			return emailledger.Reservation{Outcome: emailledger.OutcomeCapExceeded, ID: row.id}, nil
		}
		row.payloadHash = req.PayloadHash
		row.recipient = req.Recipient
		row.status = emailledger.StatusPending
		row.createdAt = now
		return emailledger.Reservation{Outcome: emailledger.OutcomeReserved, ID: row.id, Recipient: req.Recipient}, nil
	}
	if m.capExceededLocked(req, now) {
		return emailledger.Reservation{Outcome: emailledger.OutcomeCapExceeded}, nil
	}
	m.nextID++
	row := &memEmailRow{id: m.nextID, payloadHash: req.PayloadHash, recipient: req.Recipient, status: emailledger.StatusPending, createdAt: now}
	m.rows[key] = row
	m.byID[row.id] = row
	return emailledger.Reservation{Outcome: emailledger.OutcomeReserved, ID: row.id, Recipient: req.Recipient}, nil
}

func (m *memoryEmailLedger) capExceededLocked(req emailledger.Request, now time.Time) bool {
	if req.DailyCap <= 0 {
		return false
	}
	u := now.UTC()
	dayStart := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	sent := 0
	for key, row := range m.rows {
		apiKeyID, _, _ := strings.Cut(key, "\x00")
		if apiKeyID == req.APIKeyID && row.status == emailledger.StatusSent && !row.createdAt.Before(dayStart) {
			sent++
		}
	}
	return sent >= req.DailyCap
}

func (m *memoryEmailLedger) Mark(_ context.Context, id int64, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.byID[id]
	if !ok {
		return errors.New("unknown id")
	}
	row.status = status
	return nil
}

// seed inserts a row directly (in-progress / stale / failed fixtures).
func (m *memoryEmailLedger) seed(apiKeyID, idemKey, payloadKey, recipient, status string, createdAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	row := &memEmailRow{
		id:          m.nextID,
		payloadHash: emailledger.PayloadHash(payloadKey, "Subject", "<p>hi</p>"),
		recipient:   recipient,
		status:      status,
		createdAt:   createdAt,
	}
	key := apiKeyID + "\x00" + emailledger.KeyHash(idemKey)
	m.rows[key] = row
	m.byID[row.id] = row
}

// --- counting notifier + audit recorder ---

type countingNotifier struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (n *countingNotifier) SendEmail(_ context.Context, _, _, _ string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls++
	return n.err
}

func (n *countingNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.calls
}

func (n *countingNotifier) setErr(err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.err = err
}

type auditRecorder struct {
	mu      sync.Mutex
	entries []string // "tool:ok|denied:detail"
}

func (a *auditRecorder) record(_ context.Context, _ string, tool string, ok bool, detail string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	outcome := "denied"
	if ok {
		outcome = "ok"
	}
	a.entries = append(a.entries, fmt.Sprintf("%s:%s:%s", tool, outcome, detail))
}

func (a *auditRecorder) has(substr string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, e := range a.entries {
		if strings.Contains(e, substr) {
			return true
		}
	}
	return false
}

// --- helpers ---

func emailTestDeps(ledger *memoryEmailLedger, notifier *countingNotifier, audits *auditRecorder, dailyCap int) Deps {
	return Deps{
		Notifier:      notifier,
		Audit:         audits.record,
		EmailDailyCap: dailyCap,
		ledger:        ledger,
	}
}

func emailActor() *agencyauth.Actor {
	return &agencyauth.Actor{
		Type: "agent", APIKeyID: "key-1",
		Scopes: []string{"agent:write", "comms:send"},
	}
}

func callEmail(t *testing.T, ctx context.Context, session *mcp.ClientSession, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "email_send", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func emailResultText(res *mcp.CallToolResult) string {
	var sb strings.Builder
	for _, c := range res.Content {
		if v, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(v.Text)
		}
	}
	return sb.String()
}

func emailStructured(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if res.StructuredContent == nil {
		t.Fatalf("structuredContent missing: %+v", res.Content)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("structuredContent not an object: %v", err)
	}
	return decoded
}

func emailArgs(to, subject, html, idem string) map[string]any {
	args := map[string]any{"to": to, "subject": subject, "html": html}
	if idem != "" {
		args["idempotencyKey"] = idem
	}
	return args
}

func TestEmailSend_IdempotentReplayDoesNotResend(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	notifier := &countingNotifier{}
	session := connectMCP(t, ctx, emailTestDeps(newMemoryEmailLedger(), notifier, &auditRecorder{}, 100), emailActor())

	args := emailArgs("client@example.com", "Progress", "<p>hi</p>", "order-42-progress-1")
	res := callEmail(t, ctx, session, args)
	if res.IsError {
		t.Fatalf("first send failed: %s", emailResultText(res))
	}
	if got := emailStructured(t, res); got["accepted"] != true || got["duplicate"] == true {
		t.Fatalf("first send structured=%v want accepted, not duplicate", got)
	}
	if notifier.count() != 1 {
		t.Fatalf("notifier calls=%d want 1", notifier.count())
	}

	res2 := callEmail(t, ctx, session, args)
	if res2.IsError {
		t.Fatalf("replay failed: %s", emailResultText(res2))
	}
	if got := emailStructured(t, res2); got["accepted"] != true || got["duplicate"] != true || got["to"] != "client@example.com" {
		t.Fatalf("replay structured=%v want accepted+duplicate", got)
	}
	if notifier.count() != 1 {
		t.Fatalf("replay resent: notifier calls=%d want 1", notifier.count())
	}
}

func TestEmailSend_SameKeyDifferentPayloadConflicts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	notifier := &countingNotifier{}
	audits := &auditRecorder{}
	session := connectMCP(t, ctx, emailTestDeps(newMemoryEmailLedger(), notifier, audits, 100), emailActor())

	res := callEmail(t, ctx, session, emailArgs("client@example.com", "Progress", "<p>hi</p>", "order-42-progress-1"))
	if res.IsError {
		t.Fatalf("first send failed: %s", emailResultText(res))
	}
	res2 := callEmail(t, ctx, session, emailArgs("client@example.com", "Different subject", "<p>hi</p>", "order-42-progress-1"))
	if !res2.IsError || !strings.Contains(emailResultText(res2), "conflict: idempotency key already used with different payload") {
		t.Fatalf("conflict result=%q want conflict tool error", emailResultText(res2))
	}
	if notifier.count() != 1 {
		t.Fatalf("conflicting send delivered: calls=%d want 1", notifier.count())
	}
	if !audits.has("email_send:denied:email_conflict") {
		t.Fatalf("conflict not audited with email_conflict detail: %v", audits.entries)
	}
}

func TestEmailSend_DailyCapBlocksAndAuditsEmailCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	notifier := &countingNotifier{}
	audits := &auditRecorder{}
	session := connectMCP(t, ctx, emailTestDeps(newMemoryEmailLedger(), notifier, audits, 1), emailActor())

	first := emailArgs("client@example.com", "One", "<p>1</p>", "daily-cap-key-01")
	if res := callEmail(t, ctx, session, first); res.IsError {
		t.Fatalf("first send failed: %s", emailResultText(res))
	}
	// A distinct send now exceeds cap=1.
	res := callEmail(t, ctx, session, emailArgs("client@example.com", "Two", "<p>2</p>", "daily-cap-key-02"))
	if !res.IsError || !strings.Contains(emailResultText(res), "daily email limit reached for this api key") {
		t.Fatalf("cap result=%q want daily-limit tool error", emailResultText(res))
	}
	if notifier.count() != 1 {
		t.Fatalf("cap-exceeded send delivered: calls=%d want 1", notifier.count())
	}
	if !audits.has("email_send:denied:email_cap") {
		t.Fatalf("cap denial not audited with email_cap detail: %v", audits.entries)
	}
	// Replay of the already-sent key still succeeds as a duplicate:
	// the cap gates new sends, not free replays.
	replay := callEmail(t, ctx, session, first)
	if replay.IsError {
		t.Fatalf("duplicate replay under full cap failed: %s", emailResultText(replay))
	}
	if got := emailStructured(t, replay); got["duplicate"] != true {
		t.Fatalf("replay structured=%v want duplicate", got)
	}
	if notifier.count() != 1 {
		t.Fatalf("replay under cap resent: calls=%d want 1", notifier.count())
	}
}

func TestEmailSend_NoKeyLegacyStillSends(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	notifier := &countingNotifier{}
	session := connectMCP(t, ctx, emailTestDeps(newMemoryEmailLedger(), notifier, &auditRecorder{}, 100), emailActor())

	for i := 0; i < 2; i++ {
		res := callEmail(t, ctx, session, emailArgs("client@example.com", "Progress", "<p>hi</p>", ""))
		if res.IsError {
			t.Fatalf("no-key send %d failed: %s", i, emailResultText(res))
		}
		if got := emailStructured(t, res); got["accepted"] != true || got["duplicate"] == true {
			t.Fatalf("no-key send %d structured=%v want plain accepted", i, got)
		}
	}
	if notifier.count() != 2 {
		t.Fatalf("no-key sends: calls=%d want 2 (legacy behavior)", notifier.count())
	}
}

func TestEmailSend_InvalidIdempotencyKeyRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	notifier := &countingNotifier{}
	session := connectMCP(t, ctx, emailTestDeps(newMemoryEmailLedger(), notifier, &auditRecorder{}, 100), emailActor())

	res := callEmail(t, ctx, session, emailArgs("client@example.com", "Progress", "<p>hi</p>", "short"))
	if !res.IsError || !strings.Contains(emailResultText(res), "idempotencyKey must be 8-128") {
		t.Fatalf("short key result=%q want invalid-argument tool error", emailResultText(res))
	}
	if notifier.count() != 0 {
		t.Fatalf("invalid key still sent: calls=%d", notifier.count())
	}
}

func TestEmailSend_FailedSendDoesNotBlockRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	notifier := &countingNotifier{err: errors.New("resend down")}
	session := connectMCP(t, ctx, emailTestDeps(newMemoryEmailLedger(), notifier, &auditRecorder{}, 100), emailActor())

	args := emailArgs("client@example.com", "Progress", "<p>hi</p>", "retry-after-failure")
	res := callEmail(t, ctx, session, args)
	if !res.IsError || !strings.Contains(emailResultText(res), "email delivery failed") {
		t.Fatalf("failing send result=%q want delivery-failed tool error", emailResultText(res))
	}
	notifier.setErr(nil)
	res2 := callEmail(t, ctx, session, args)
	if res2.IsError {
		t.Fatalf("retry after failure blocked: %s", emailResultText(res2))
	}
	if notifier.count() != 2 {
		t.Fatalf("retry calls=%d want 2 (1 failed + 1 delivered)", notifier.count())
	}
	// Now sent: a third identical call is a duplicate.
	res3 := callEmail(t, ctx, session, args)
	if res3.IsError || emailStructured(t, res3)["duplicate"] != true {
		t.Fatalf("post-retry replay=%q want duplicate success", emailResultText(res3))
	}
	if notifier.count() != 2 {
		t.Fatalf("post-retry replay resent: calls=%d want 2", notifier.count())
	}
}

func TestEmailSend_PendingInProgressAndStaleReclaim(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	notifier := &countingNotifier{}
	ledger := newMemoryEmailLedger()
	// One live pending (seeded a second ago) and one stale (3 min ago,
	// sender presumed dead). Recipient keys match PayloadHash
	// normalization (subject "Subject", html "<p>hi</p>" in seed()).
	ledger.seed("key-1", "inflight-key-1", "client@example.com", "client@example.com", emailledger.StatusPending, time.Now().Add(-time.Second))
	ledger.seed("key-1", "stale-key-0001", "client@example.com", "client@example.com", emailledger.StatusPending, time.Now().Add(-3*time.Minute))
	session := connectMCP(t, ctx, emailTestDeps(ledger, notifier, &auditRecorder{}, 100), emailActor())

	res := callEmail(t, ctx, session, emailArgs("client@example.com", "Subject", "<p>hi</p>", "inflight-key-1"))
	if !res.IsError || !strings.Contains(emailResultText(res), "send in progress, retry shortly") {
		t.Fatalf("in-progress result=%q want retry-shortly tool error", emailResultText(res))
	}
	if notifier.count() != 0 {
		t.Fatalf("in-progress send delivered: calls=%d want 0", notifier.count())
	}

	res2 := callEmail(t, ctx, session, emailArgs("client@example.com", "Subject", "<p>hi</p>", "stale-key-0001"))
	if res2.IsError {
		t.Fatalf("stale pending reclaim failed: %s", emailResultText(res2))
	}
	if notifier.count() != 1 {
		t.Fatalf("stale reclaim calls=%d want 1", notifier.count())
	}
}
