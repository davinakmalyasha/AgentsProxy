package intake

import (
	"net/http"
	"net/http/httptest"
	"testing"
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
