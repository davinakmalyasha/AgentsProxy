package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSameOrigin(t *testing.T) {
	t.Setenv("VERCEL", "")
	h := SameOrigin("https://app.example.com")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	cases := []struct {
		name   string
		origin string
		target string
		host   string
		remote string
		xfp    string
		want   int
	}{
		{name: "no origin (CLI)", target: "http://api.example.com", host: "api.example.com", want: http.StatusOK},
		{name: "same origin", origin: "http://api.example.com", target: "http://api.example.com", host: "api.example.com", want: http.StatusOK},
		{name: "same HTTPS origin", origin: "https://api.example.com", target: "https://api.example.com", host: "api.example.com", want: http.StatusOK},
		{name: "default HTTP port", origin: "http://api.example.com:80", target: "http://api.example.com", host: "api.example.com", want: http.StatusOK},
		{name: "default HTTPS port", origin: "https://api.example.com:443", target: "https://api.example.com", host: "api.example.com", want: http.StatusOK},
		{name: "configured frontend", origin: "https://app.example.com", target: "http://api.example.com", host: "api.example.com", want: http.StatusOK},
		{name: "frontend scheme downgrade", origin: "http://app.example.com", target: "http://api.example.com", host: "api.example.com", want: http.StatusForbidden},
		{name: "API scheme downgrade", origin: "http://api.example.com", target: "https://api.example.com", host: "api.example.com", want: http.StatusForbidden},
		{name: "port mismatch", origin: "https://api.example.com:444", target: "https://api.example.com", host: "api.example.com", want: http.StatusForbidden},
		{name: "trusted TLS edge", origin: "https://api.example.com", target: "http://api.example.com", host: "api.example.com", remote: "127.0.0.1:1234", xfp: "https", want: http.StatusOK},
		{name: "untrusted TLS header", origin: "https://api.example.com", target: "http://api.example.com", host: "api.example.com", remote: "203.0.113.7:1234", xfp: "https", want: http.StatusForbidden},
		{name: "origin with path", origin: "https://app.example.com/path", target: "http://api.example.com", host: "api.example.com", want: http.StatusForbidden},
		{name: "origin with credentials", origin: "https://user@app.example.com", target: "http://api.example.com", host: "api.example.com", want: http.StatusForbidden},
		{name: "attacker", origin: "https://evil.example.com", target: "http://api.example.com", host: "api.example.com", want: http.StatusForbidden},
		{name: "null", origin: "null", target: "http://api.example.com", host: "api.example.com", want: http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := tc.target
			if target == "" {
				target = "http://api.example.com"
			}
			req := httptest.NewRequest(http.MethodPost, target+"/api/v1/client/orders", nil)
			req.Host = tc.host
			if tc.remote != "" {
				req.RemoteAddr = tc.remote
			}
			if tc.xfp != "" {
				req.Header.Set("X-Forwarded-Proto", tc.xfp)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("status=%d want=%d", rec.Code, tc.want)
			}
		})
	}
}

func TestSameOriginAppendModeAndExtraRegistryOrigin(t *testing.T) {
	t.Setenv("VERCEL", "")
	allowedExtra := func(origin string) bool { return origin == "https://portal.example.com" }
	h := SameOriginWith("https://app.example.com", "append", allowedExtra)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	spoof := httptest.NewRequest(http.MethodPost, "http://api.example.com/api/v1/client/orders", nil)
	spoof.Host = "api.example.com"
	spoof.RemoteAddr = "127.0.0.1:1234"
	spoof.Header.Set("X-Forwarded-Proto", "https, http")
	spoof.Header.Set("Origin", "https://api.example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, spoof)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("append-mode leftmost XFP spoof status=%d, want 403", rec.Code)
	}

	extra := httptest.NewRequest(http.MethodPost, "http://api.example.com/api/v1/client/orders", nil)
	extra.Host = "api.example.com"
	extra.Header.Set("Origin", "https://portal.example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, extra)
	if rec.Code != http.StatusOK {
		t.Fatalf("DB/static extra origin status=%d, want 200", rec.Code)
	}
}

func TestSetSessionCookiePolicy(t *testing.T) {
	const ttl = 30 * 24 * time.Hour

	dev := httptest.NewRecorder()
	setSessionCookie(dev, "dev-token", ttl, false)
	devCookie := dev.Result().Cookies()[0]
	if devCookie.Name != CookieName || devCookie.Value != "dev-token" {
		t.Fatalf("unexpected cookie %+v", devCookie)
	}
	if devCookie.MaxAge != int(ttl.Seconds()) {
		t.Fatalf("MaxAge = %d, want %d (30 days)", devCookie.MaxAge, int(ttl.Seconds()))
	}
	if devCookie.Secure {
		t.Fatal("development cookie must not require Secure")
	}
	if devCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("development SameSite = %v, want Strict", devCookie.SameSite)
	}

	prod := httptest.NewRecorder()
	setSessionCookie(prod, "prod-token", ttl, true)
	prodCookie := prod.Result().Cookies()[0]
	if !prodCookie.Secure {
		t.Fatal("production cookie must be Secure")
	}
	if prodCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("production SameSite = %v, want Strict", prodCookie.SameSite)
	}
	if prodCookie.MaxAge != 2592000 {
		t.Fatalf("production MaxAge = %d, want 2592000", prodCookie.MaxAge)
	}
}
