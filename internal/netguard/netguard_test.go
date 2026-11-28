package netguard

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestBlocked(t *testing.T) {
	cases := []struct {
		addr string
		o    Options
		want bool
	}{
		{"127.0.0.1", Options{}, true},
		{"127.0.0.1", Options{AllowLoopback: true}, false},
		{"::1", Options{}, true},
		{"10.0.0.5", Options{}, true},
		{"10.0.0.5", Options{AllowPrivate: true}, false},
		{"172.16.4.4", Options{}, true},
		{"192.168.1.1", Options{}, true},
		{"169.254.169.254", Options{AllowPrivate: true}, true},
		{"100.100.100.200", Options{AllowPrivate: true}, true},
		{"100.64.1.1", Options{AllowPrivate: true}, true},
		{"0.0.0.0", Options{}, true},
		{"224.0.0.1", Options{}, true},
		{"8.8.8.8", Options{}, false},
		{"2606:4700:4700::1111", Options{}, false},
		{"::ffff:10.0.0.1", Options{}, true},
		{"0.0.0.1", Options{}, true},
		{"192.0.2.1", Options{}, true},
		{"198.18.0.1", Options{}, true},
		{"240.0.0.1", Options{}, true},
		{"64:ff9b::a9fe:a9fe", Options{}, true},
		{"2002:0a00:0001::1", Options{}, true},
		{"fec0::1", Options{}, true},
	}
	for _, tc := range cases {
		ip := netip.MustParseAddr(tc.addr)
		if got := Blocked(ip, tc.o); got != tc.want {
			t.Errorf("Blocked(%s, %+v) = %v, want %v", tc.addr, tc.o, got, tc.want)
		}
	}
}

func TestValidateURL(t *testing.T) {
	dev := Options{AllowLoopback: true}
	cases := []struct {
		url string
		o   Options
		ok  bool
	}{
		{"https://example.com/hook", Options{}, true},
		{"https://example.com:443/hook", Options{}, true},
		{"https://example.com:8443/hook", Options{}, false},
		{"http://example.com/hook", Options{}, false},
		{"http://127.0.0.1:9000/mcp", dev, true},
		{"http://127.0.0.1:9000/mcp", Options{}, false},
		{"https://user:pass@example.com/hook", Options{}, false},
		{"file:///etc/passwd", Options{}, false},
		{"", Options{}, false},
	}
	for _, tc := range cases {
		_, err := ValidateURL(tc.url, tc.o)
		if (err == nil) != tc.ok {
			t.Errorf("ValidateURL(%q) err=%v, want ok=%v", tc.url, err, tc.ok)
		}
	}
}

func TestCheckHostRejectsMetadataName(t *testing.T) {
	o := Options{AllowPrivate: true}
	for _, host := range []string{"169.254.169.254", "100.100.100.200", "0.0.0.0"} {
		if err := CheckHost(context.Background(), host, o); err == nil {
			t.Errorf("CheckHost(%q) = nil, want rejection", host)
		}
	}
	if err := CheckHost(context.Background(), "8.8.8.8", o); err != nil {
		t.Errorf("CheckHost(public) = %v, want nil", err)
	}
}

func TestClientRejectsRedirectAndLoopback(t *testing.T) {
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer loop.Close()

	// With loopback disallowed the dial must fail, regardless of redirects.
	if _, err := NewClient(0, Options{}).Get(loop.URL); err == nil {
		t.Fatal("loopback dial was allowed")
	}

	// With loopback allowed, a redirect must be returned, not followed.
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, loop.URL+"/next", http.StatusFound)
	}))
	defer redirector.Close()
	client := NewClient(0, Options{AllowLoopback: true})
	resp, err := client.Get(redirector.URL)
	if err != nil {
		t.Fatalf("redirect request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302 (redirect must not be followed)", resp.StatusCode)
	}
}
