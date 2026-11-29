// Package requestip resolves the caller IP with one trust boundary for
// every surface: platform rate limiting, public chat history, agency
// rate limiting, and audit rows.
//
// X-Real-IP / X-Forwarded-For are honored only when the TCP peer is a
// trusted proxy. Vercel overwrites X-Forwarded-For at its edge, so
// VERCEL=1 is itself a trust boundary. Everywhere else the socket peer
// wins, which means a direct client cannot choose its own rate-limit
// bucket or forge an audit IP by sending headers.
package requestip

import (
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
)

var (
	trustedMu   sync.RWMutex
	trustedNets []netip.Prefix
	proxyMode   = "overwrite"
	configured  bool
)

func defaultTrusted() []netip.Prefix {
	return []netip.Prefix{
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("::1/128"),
	}
}

func parseTrustedCIDRs(cidrs []string) []netip.Prefix {
	nets := defaultTrusted()
	for _, part := range cidrs {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "/") {
			// A bare IPv6 proxy address used to become an IPv6 /32,
			// trusting an enormous range. Use the address's full width.
			ip, err := netip.ParseAddr(part)
			if err != nil {
				continue
			}
			bits := ip.Unmap().BitLen()
			part = ip.String() + "/" + strconv.Itoa(bits)
		}
		if p, err := netip.ParsePrefix(part); err == nil {
			nets = append(nets, p)
		}
	}
	return nets
}

// ConfigureTrustedProxies installs the trusted-proxy set. Invalid entries
// are skipped (fail closed: an unparsable CIDR trusts nothing new).
// Unconfigured processes keep loopback-only trust.
func ConfigureTrustedProxies(cidrs []string) {
	ConfigureTrustedProxiesWithMode(cidrs, "overwrite")
}

// ConfigureTrustedProxiesWithMode installs the trusted-proxy set and the
// explicit forwarding topology. overwrite trusts the leftmost XFF entry
// because the edge owns it; append walks right-to-left past trusted hops.
func ConfigureTrustedProxiesWithMode(cidrs []string, mode string) {
	if mode != "append" {
		mode = "overwrite"
	}
	trustedMu.Lock()
	defer trustedMu.Unlock()
	trustedNets = parseTrustedCIDRs(cidrs)
	proxyMode = mode
	configured = true
}

func currentTrusted() []netip.Prefix {
	trustedMu.RLock()
	defer trustedMu.RUnlock()
	if !configured {
		return defaultTrusted()
	}
	return trustedNets
}

func currentMode() string {
	trustedMu.RLock()
	defer trustedMu.RUnlock()
	return proxyMode
}

func onVercel() bool {
	return strings.TrimSpace(os.Getenv("VERCEL")) == "1"
}

// TrustedPeer reports whether the TCP peer may set forwarding headers.
func TrustedPeer(remoteAddr string) bool {
	if onVercel() {
		return true
	}
	return trustedPeerAddr(remoteAddr)
}

func trustedPeerAddr(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	for _, p := range currentTrusted() {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func cleanIP(s string) string {
	ip, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || !ip.IsValid() {
		return ""
	}
	// Unmap ::ffff:1.2.3.4 and strip IPv6 zones so all spellings of the
	// same caller share one limiter/audit identity.
	ip = ip.Unmap()
	if ip.Is6() {
		ip = ip.WithZone("")
	}
	return ip.String()
}

// RateKey canonicalizes an address for rate-limit buckets. IPv6 clients
// routinely control an entire /64, so keying on the full address hands them
// unlimited fresh buckets. IPv4 keeps /32.
func RateKey(ip string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return strings.TrimSpace(ip)
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	addr = addr.WithZone("")
	p, err := addr.Prefix(64)
	if err != nil {
		return addr.String()
	}
	return p.Masked().String()
}

// ClientIP returns the caller IP: forwarding headers only from trusted
// peers, else the TCP peer with the port stripped. It never returns an
// empty string, so Redis keys stay well-formed.
func ClientIP(r *http.Request) string {
	// Single VERCEL lookup per request (was two: TrustedPeer + below).
	isVercel := onVercel()
	if isVercel {
		// Vercel controls X-Vercel-Forwarded-For and X-Forwarded-For at
		// its edge. Prefer the platform-specific header when present.
		if xff := r.Header.Get("X-Vercel-Forwarded-For"); xff != "" {
			if ip := cleanIP(strings.Split(xff, ",")[0]); ip != "" {
				return ip
			}
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if ip := cleanIP(strings.Split(xff, ",")[0]); ip != "" {
				return ip
			}
		}
		if ip := cleanIP(r.Header.Get("X-Real-IP")); ip != "" {
			return ip
		}
	} else if trustedPeerAddr(r.RemoteAddr) {
		if currentMode() == "append" {
			// The proxy appends the TCP peer to XFF. Walk from the nearest
			// hop leftwards, skip every trusted proxy, and take the first
			// untrusted address. A client-supplied leftmost entry therefore
			// cannot choose its own bucket.
			parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
			for i := len(parts) - 1; i >= 0; i-- {
				ip := cleanIP(parts[i])
				if ip == "" {
					continue
				}
				addr, _ := netip.ParseAddr(ip)
				trusted := false
				for _, p := range currentTrusted() {
					if p.Contains(addr) {
						trusted = true
						break
					}
				}
				if !trusted {
					return ip
				}
			}
		} else {
			// overwrite: the edge owns the leftmost XFF entry. Prefer it
			// over X-Real-IP so a client-controlled X-Real-IP cannot win
			// when both headers are present.
			if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
				if ip := cleanIP(strings.Split(xff, ",")[0]); ip != "" {
					return ip
				}
			}
			if ip := cleanIP(r.Header.Get("X-Real-IP")); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := cleanIP(host); ip != "" {
		return ip
	}
	return "unknown"
}
