package validation

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"
)

// AllowPrivateOutboundEnv names an environment variable that, when set to
// "true", disables the private-address (SSRF) checks for every outbound
// request. It exists solely so the kind e2e suite can point webhooks and HLS
// manifests at in-cluster services; never set it in production.
const AllowPrivateOutboundEnv = "UNSAFE_ALLOW_PRIVATE_OUTBOUND"

// PrivateOutboundForced reports whether AllowPrivateOutboundEnv is enabled.
func PrivateOutboundForced() bool {
	return os.Getenv(AllowPrivateOutboundEnv) == "true"
}

// ValidateOutboundURL validates that the URL is http/https and resolves to a public IP unless allowPrivate is true.
func ValidateOutboundURL(ctx context.Context, rawURL string, allowPrivate bool) error {
	allowPrivate = allowPrivate || PrivateOutboundForced()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("parse url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("unsupported scheme: %s", parsed.Scheme)
	}
	host := parsed.Hostname()
	if host == "" {
		return fmt.Errorf("missing host")
	}

	if ip := net.ParseIP(host); ip != nil {
		if !allowPrivate && isPrivateIP(ip) {
			return fmt.Errorf("private ip not allowed")
		}
		return nil
	}

	// Re-resolve at dial time by returning an error if host resolves only to private
	// addresses OR set up a transport that will enforce IP checks at dial time.
	// Here we perform an initial resolution check and also provide a helper to
	// create an http.Client with a DialContext that enforces the same checks.
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("resolve host: %w", err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("no resolved ip")
	}
	if allowPrivate {
		return nil
	}
	for _, ipAddr := range ips {
		if isPrivateIP(ipAddr.IP) {
			return fmt.Errorf("private ip not allowed")
		}
	}
	return nil
}

// NewSafeHTTPClient returns an http.Client whose Transport resolves hostnames at
// dial time and enforces isPrivateIP checks to mitigate DNS rebinding/TOCTOU.
func NewSafeHTTPClient(timeout time.Duration) *http.Client {
	return NewSafeHTTPClientWithPrivate(timeout, false)
}

// NewSafeHTTPClientWithPrivate allows optionally permitting private IPs for trusted endpoints.
func NewSafeHTTPClientWithPrivate(timeout time.Duration, allowPrivate bool) *http.Client {
	allowPrivate = allowPrivate || PrivateOutboundForced()
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ipAddr := range ips {
				ip := ipAddr.IP
				if !allowPrivate && isPrivateIP(ip) {
					continue
				}
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
			}
			return nil, fmt.Errorf("no allowed ip to dial for host %s", host)
		},
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: false},
	}
	return &http.Client{Transport: transport, Timeout: timeout}
}

// blockedNets lists address ranges that must never be reachable from outbound
// requests, in addition to what net.IP's helper methods already classify.
var blockedNets = mustParseCIDRs(
	// IPv4
	"0.0.0.0/8",       // "this" network
	"100.64.0.0/10",   // CGNAT (RFC 6598)
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // TEST-NET-1
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // TEST-NET-2
	"203.0.113.0/24",  // TEST-NET-3
	"240.0.0.0/4",     // reserved + broadcast
	// IPv6
	"::/128",         // unspecified
	"100::/64",       // discard-only
	"2001::/32",      // Teredo
	"2001:db8::/32",  // documentation
	"2002::/16",      // 6to4
	"64:ff9b:1::/48", // local-use NAT64 (RFC 8215), layout unknown
	"fc00::/7",       // unique local
	"fe80::/10",      // link local
	"ff00::/8",       // multicast
)

// nat64WellKnown embeds an IPv4 address in the last 32 bits (RFC 6052 /96 layout).
// The local-use prefix 64:ff9b:1::/48 (RFC 8215) may use other embedding layouts,
// so it is blocked outright via blockedNets instead of being decoded.
var nat64WellKnown = mustParseCIDRs("64:ff9b::/96")[0]

func mustParseCIDRs(cidrs ...string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		nets = append(nets, n)
	}
	return nets
}

func isPrivateIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	// Normalize IPv4-mapped IPv6 (::ffff:a.b.c.d) to plain IPv4.
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	} else if len(ip) == net.IPv6len {
		// NAT64: judge by the embedded IPv4 address.
		if nat64WellKnown.Contains(ip) {
			return isPrivateIP(net.IP(ip[12:16]))
		}
		// IPv4-compatible (::a.b.c.d, deprecated): judge by the embedded address.
		allZero := true
		for _, b := range ip[:12] {
			if b != 0 {
				allZero = false
				break
			}
		}
		if allZero {
			return true
		}
	} else {
		return true
	}
	if !ip.IsGlobalUnicast() {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalMulticast() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, n := range blockedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// CheckPrivateOutboundAllowed refuses the combination of the unsafe
// private-outbound override and a production environment. Callers should
// abort startup on error.
func CheckPrivateOutboundAllowed(environment string) error {
	if PrivateOutboundForced() && environment == "production" {
		return fmt.Errorf("%s=true is not allowed when ENVIRONMENT=production", AllowPrivateOutboundEnv)
	}
	return nil
}
