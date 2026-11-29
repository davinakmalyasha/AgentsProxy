// Package netguard is the shared egress boundary for outbound HTTP that
// can be influenced by configuration or an operator: webhook delivery,
// MCP servers, and push fan-out.
//
// Validation at URL-parse time is not enough. DNS can resolve to a
// private address, and a public URL can 302 to one. The dialer therefore
// checks the address it is actually about to connect to, which closes
// both DNS rebinding and redirect pivots.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// Options controls which non-public destinations are permitted. The
// production default is neither: loopback and RFC1918 are both blocked.
type Options struct {
	AllowLoopback bool
	// AllowPrivate permits RFC1918/ULA but never link-local metadata.
	AllowPrivate bool
}

var errBlocked = errors.New("netguard: destination address is not allowed")

// FromEnv is the deployment policy: loopback is allowed only in a
// process explicitly labelled development. ENV is validated strictly at
// boot (config.Load), so a typo cannot select this branch.
func FromEnv() Options {
	env := strings.ToLower(strings.TrimSpace(os.Getenv("ENV")))
	// Unset defaults to development, matching config.Load. Anything else
	// must be spelled "development" to unlock loopback.
	allowLoopback := env == "" || env == "development"
	return Options{AllowLoopback: allowLoopback}
}

// cgnat is the carrier-grade NAT block, which netip does not classify
// as private but is equally non-public.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// specialUse covers reserved/documentation/transition ranges that netip
// does not classify as private. NAT64/6to4/Teredo can embed an IPv4 address
// that reaches an internal service even though the outer IPv6 address looks
// globally routable.
var specialUse = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("fec0::/10"),
}

// Blocked reports whether an address must not be dialed.
func Blocked(ip netip.Addr, o Options) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.Unmap()
	for _, p := range specialUse {
		if p.Contains(ip) {
			return true
		}
	}
	switch {
	case ip.IsUnspecified(), ip.IsMulticast(),
		ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast(),
		// Cloud metadata service; link-local already covers 169.254.169.254,
		// but keep the explicit alias for readers.
		ip == netip.MustParseAddr("169.254.169.254"),
		ip == netip.MustParseAddr("169.254.170.2"),
		ip == netip.MustParseAddr("100.100.100.200"):
		return true
	case ip.IsLoopback() && !o.AllowLoopback:
		return true
	case ip.IsPrivate() && !o.AllowPrivate:
		return true
	case cgnat.Contains(ip):
		// Carrier-grade NAT doubles as cloud metadata (100.100.100.200
		// is Alibaba's). Private infrastructure never lives here, so
		// this stays blocked even when RFC1918 is permitted.
		return true
	}
	return false
}

// ValidateURL checks the syntax of an outbound endpoint. It does not
// resolve; use CheckHost for the create-time DNS check and the dialer for
// the authoritative check.
func ValidateURL(raw string, o Options) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("netguard: empty url")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("netguard: invalid url: %w", err)
	}
	if u.User != nil {
		return nil, errors.New("netguard: urls must not carry credentials")
	}
	if u.Hostname() == "" {
		return nil, errors.New("netguard: url has no host")
	}
	host := strings.ToLower(u.Hostname())
	loopback := host == "localhost" || isLoopbackLiteral(host)
	switch strings.ToLower(u.Scheme) {
	case "https":
		if port := u.Port(); port != "" && port != "443" {
			return nil, fmt.Errorf("netguard: https url must use port 443, got %s", port)
		}
	case "http":
		// Plain HTTP is only acceptable for a loopback service in local
		// development (an MCP server on 127.0.0.1). Never for a public
		// endpoint, where it would also mean an unauthenticated hop.
		if !loopback || !o.AllowLoopback {
			return nil, errors.New("netguard: http is only allowed for loopback in development")
		}
	default:
		return nil, fmt.Errorf("netguard: unsupported scheme %q", u.Scheme)
	}
	return u, nil
}

func isLoopbackLiteral(host string) bool {
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// CheckHost resolves the host once and rejects a name that currently
// points at a blocked address. Resolution is best-effort: a transient
// resolver failure does not reject the URL (the dialer still enforces),
// but a successful lookup that lands on a blocked address does.
func CheckHost(ctx context.Context, host string, o Options) error {
	if host == "" {
		return errors.New("netguard: empty host")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if Blocked(ip, o) {
			return errBlocked
		}
		return nil
	}
	// A hostname lookup with a short bound; the caller already validated
	// syntax. Localhost is a name, not a literal, on most systems.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil
	}
	for _, ip := range addrs {
		if Blocked(ip, o) {
			return errBlocked
		}
	}
	return nil
}

// NewClient returns an HTTP client whose dialer enforces Options on the
// resolved address, and which never follows redirects. Callers that
// legitimately need redirects must re-validate every hop; none of ours do.
func NewClient(timeout time.Duration, o Options) *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("netguard: dial address: %w", err)
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("netguard: dial address: %w", err)
			}
			if Blocked(ip, o) {
				return fmt.Errorf("%w (%s)", errBlocked, ip)
			}
			return nil
		},
	}
	tr := &http.Transport{
		Proxy:                 nil, // an env proxy would bypass the dial guard
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		MaxConnsPerHost:       8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
