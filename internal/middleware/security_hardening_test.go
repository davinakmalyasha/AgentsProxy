package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRequestIDRejectsHostileValue(t *testing.T) {
	h := RequestID()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(HeaderRequestID, "bad value\r\nX-Injected: yes")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	got := rec.Header().Get(HeaderRequestID)
	if strings.ContainsAny(got, " \r\n") {
		t.Fatalf("hostile request id was reflected: %q", got)
	}
	if !requestIDRe.MatchString(got) {
		t.Fatalf("generated id %q does not match the safe grammar", got)
	}
}

func TestLocalFallbackBoundsBurst(t *testing.T) {
	localMu.Lock()
	localBuckets = map[string]*localBucket{}
	localOrder.Init()
	localSwept = time.Time{}
	localMu.Unlock()

	const limit = 2
	for i := 0; i < limit; i++ {
		if !localAllow("test-scope", "k", limit) {
			t.Fatalf("call %d denied below the limit", i+1)
		}
	}
	if localAllow("test-scope", "k", limit) {
		t.Fatal("call above the limit was allowed")
	}
	if !localAllow("test-scope", "other", limit) {
		t.Fatal("independent key was denied")
	}
}

func TestCORSVaryAlwaysPresent(t *testing.T) {
	h := CORS([]string{"*"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(rec.Header().Get("Vary"), "Origin") {
		t.Fatalf("Vary = %q, want Origin", rec.Header().Get("Vary"))
	}
}

func TestForceHTTPSRedirectsDirectPlainHTTP(t *testing.T) {
	h := ForceHTTPS("api.example.com")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "http://api.example.com/v1/chat?q=1", nil)
	req.RemoteAddr = "203.0.113.7:443"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPermanentRedirect {
		t.Fatalf("status = %d, want 308", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "https://api.example.com/v1/chat?q=1" {
		t.Fatalf("Location = %q, want canonical HTTPS target", loc)
	}
}

func TestForceHTTPSDoesNotReflectUntrustedHost(t *testing.T) {
	h := ForceHTTPS()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, host := range []string{"evil.example", "api.example.com@evil.example", "api.example.com\\@evil.example", "api.example.com:bad"} {
		req := httptest.NewRequest(http.MethodGet, "http://api.example.com/v1/chat", nil)
		req.Host = host
		req.RemoteAddr = "203.0.113.7:443"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("Host %q: status=%d, want 400", host, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Errorf("Host %q was reflected in Location %q", host, loc)
		}
	}
}

func TestForceHTTPSHostAllowlistAndLoopbackDefault(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	allowed := ForceHTTPS("api.example.com")(next)
	req := httptest.NewRequest(http.MethodGet, "http://evil.example/v1/chat", nil)
	req.Host = "evil.example"
	rec := httptest.NewRecorder()
	allowed.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Fatalf("non-allowlisted Host: status=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}

	local := ForceHTTPS()(next)
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/healthz", nil)
	req.RemoteAddr = "203.0.113.7:443"
	rec = httptest.NewRecorder()
	local.ServeHTTP(rec, req)
	if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != "https://127.0.0.1:8080/healthz" {
		t.Fatalf("loopback redirect: status=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestForceHTTPSAppendModeUsesRightmostProto(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	h := ForceHTTPSMode("append", "api.example.com")(next)
	req := httptest.NewRequest(http.MethodGet, "http://api.example.com/v1/chat", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-Proto", "https, http")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPermanentRedirect {
		t.Fatalf("client-spoofed leftmost XFP status=%d, want redirect", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "http://api.example.com/v1/chat", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-Proto", "http, https")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("trusted rightmost XFP status=%d, want 200", rec.Code)
	}
}

func TestForceHTTPSAllowsTrustedEdgeAndHealthProbe(t *testing.T) {
	h := ForceHTTPS()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	edge := httptest.NewRequest(http.MethodGet, "http://api.example.com/v1/chat", nil)
	edge.RemoteAddr = "127.0.0.1:1234"
	edge.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, edge)
	if rec.Code != http.StatusOK {
		t.Fatalf("trusted edge status = %d, want 200", rec.Code)
	}

	probe := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/healthz", nil)
	probe.RemoteAddr = "127.0.0.1:1234"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, probe)
	if rec.Code != http.StatusOK {
		t.Fatalf("health probe status = %d, want 200", rec.Code)
	}

	spoof := httptest.NewRequest(http.MethodGet, "http://api.example.com/v1/chat", nil)
	spoof.RemoteAddr = "203.0.113.7:443"
	spoof.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, spoof)
	if rec.Code == http.StatusOK {
		t.Fatal("untrusted peer spoofed X-Forwarded-Proto")
	}
}
