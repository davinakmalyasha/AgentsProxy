package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/cache"
	"github.com/davinakmalyasha/agents-proxy/internal/llm"
)

func quotaChatHandler(h *quotaChatHarness, providerURL string) http.HandlerFunc {
	client := llm.New(providerURL, "sk-test", "mock-model", 1024)
	return NewChat(h.pool, &cache.Client{DB: h.pool, RDB: h.redis}, client, h.redis, 100000).ServeHTTP
}

func quotaChatRequest(ctx context.Context, handler http.HandlerFunc) *httptest.ResponseRecorder {
	body := `{"client_token":"` + quotaChatToken + `","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat", bytes.NewBufferString(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func quotaChatReservationState(t *testing.T, h *quotaChatHarness) (status string, usageRows int) {
	t.Helper()
	var clientID string
	if err := h.pool.QueryRow(context.Background(), `SELECT id::text FROM clients WHERE tenant_id=$1`, quotaChatTenant).Scan(&clientID); err != nil {
		t.Fatal(err)
	}
	if err := h.pool.QueryRow(context.Background(), `SELECT status FROM public.quota_reservations WHERE client_id=$1`, clientID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err := h.pool.QueryRow(context.Background(), `SELECT count(*) FROM public.usage WHERE client_id=$1`, clientID).Scan(&usageRows); err != nil {
		t.Fatal(err)
	}
	return status, usageRows
}

func TestChatSuccessfulMissingUsageRetainsReservation(t *testing.T) {
	h := setupQuotaChatHarness(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": "hello"}}},
		})
	}))
	defer provider.Close()

	rec := quotaChatRequest(context.Background(), quotaChatHandler(h, provider.URL))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	status, rows := quotaChatReservationState(t, h)
	if status != "committed" || rows != 1 {
		t.Fatalf("status=%s usage_rows=%d want committed/1 (provider fallback tokens are still billable)", status, rows)
	}
	var actual int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT actual_tokens FROM public.quota_reservations r
		  WHERE r.client_id=(SELECT id FROM clients WHERE tenant_id=$1)`,
		quotaChatTenant).Scan(&actual); err != nil {
		t.Fatal(err)
	}
	if actual <= 0 {
		t.Fatalf("actual_tokens=%d want positive fallback usage", actual)
	}
}

func TestChatKnownUsageCommitsReservationAndUsageTogether(t *testing.T) {
	h := setupQuotaChatHarness(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": "hello"}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 20},
		})
	}))
	defer provider.Close()

	rec := quotaChatRequest(context.Background(), quotaChatHandler(h, provider.URL))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	status, rows := quotaChatReservationState(t, h)
	if status != "committed" || rows != 1 {
		t.Fatalf("status=%s usage_rows=%d want committed/1", status, rows)
	}
	var linked int
	if err := h.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM public.quota_reservations r JOIN public.usage u ON u.id=r.usage_id
		WHERE r.client_id=(SELECT id FROM clients WHERE tenant_id=$1)
		  AND r.actual_tokens=30`, quotaChatTenant).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	if linked != 1 {
		t.Fatalf("linked actual rows=%d want 1", linked)
	}
}

func TestChatOneSidedUsageCommitsKnownTokens(t *testing.T) {
	h := setupQuotaChatHarness(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": "hello"}}},
			"usage":   map[string]int{"prompt_tokens": 0, "completion_tokens": 15},
		})
	}))
	defer provider.Close()

	rec := quotaChatRequest(context.Background(), quotaChatHandler(h, provider.URL))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	status, rows := quotaChatReservationState(t, h)
	if status != "committed" || rows != 1 {
		t.Fatalf("status=%s usage_rows=%d want committed/1 for one-sided usage", status, rows)
	}
	var actual int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT actual_tokens FROM public.quota_reservations r
		  WHERE r.client_id=(SELECT id FROM clients WHERE tenant_id=$1)`,
		quotaChatTenant).Scan(&actual); err != nil {
		t.Fatal(err)
	}
	if actual != 15 {
		t.Fatalf("actual_tokens=%d want 15", actual)
	}
}

func TestChatKnownProviderErrorReleasesReservation(t *testing.T) {
	h := setupQuotaChatHarness(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("provider blew up"))
	}))
	defer provider.Close()

	rec := quotaChatRequest(context.Background(), quotaChatHandler(h, provider.URL))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	status, rows := quotaChatReservationState(t, h)
	if status != "released" || rows != 0 {
		t.Fatalf("status=%s usage_rows=%d want released/0", status, rows)
	}
}

func TestChatInterruptedProviderRetainsReservation(t *testing.T) {
	h := setupQuotaChatHarness(t)
	started := make(chan struct{})
	releaseProvider := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-releaseProvider:
		}
	}))
	defer provider.Close()
	defer close(releaseProvider)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- quotaChatRequest(ctx, quotaChatHandler(h, provider.URL)) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("provider was not reached")
	}
	cancel()
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("chat handler did not finish after cancellation")
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	status, rows := quotaChatReservationState(t, h)
	if status != "active" || rows != 0 {
		t.Fatalf("status=%s usage_rows=%d want active/0 after interruption", status, rows)
	}
}

func quotaSSEChatMock(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":18}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
}

type failingEventWriter struct {
	header http.Header
	status int
}

func (w *failingEventWriter) Header() http.Header       { return w.header }
func (w *failingEventWriter) WriteHeader(status int)    { w.status = status }
func (w *failingEventWriter) Write([]byte) (int, error) { return 0, errors.New("client disconnected") }
func (w *failingEventWriter) Flush()                    {}

func TestChatStreamWriteInterruptionRetainsReservation(t *testing.T) {
	h := setupQuotaChatHarness(t)
	provider := quotaSSEChatMock(t)
	defer provider.Close()
	client := llm.New(provider.URL, "sk-test", "mock-model", 1024)
	handler := NewChat(h.pool, &cache.Client{DB: h.pool, RDB: h.redis}, client, h.redis, 100000).ServeStream
	body := `{"client_token":"` + quotaChatToken + `","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/stream", bytes.NewBufferString(body))
	rec := &failingEventWriter{header: make(http.Header)}
	handler(rec, req)
	if rec.status != http.StatusOK {
		t.Fatalf("status=%d want 200", rec.status)
	}
	status, rows := quotaChatReservationState(t, h)
	if status != "active" || rows != 0 {
		t.Fatalf("status=%s usage_rows=%d want active/0 after stream disconnect", status, rows)
	}
}
