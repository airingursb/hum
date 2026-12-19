package events

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

// errRefused is an attempt the egress policy stopped before anything was
// sent: a non-https URL without Config.AllowHTTP, or an address in a refused
// range without Config.AllowInternal.
var errRefused = errors.New("refused by policy")

// errDelivery stands in for every other transport failure in last_error:
// a timeout, a refused or reset connection, an unreachable host, a TLS
// failure. GET /webhooks shows last_error to the hook's owner, and telling
// "timeout" from "connection refused" from "no route to host" would let them
// probe which hosts and ports answer once Config.AllowInternal is on, or on
// hosts they could not reach themselves; the full error goes to the log only.
var errDelivery = errors.New("delivery failed")

// Address ranges refused on top of the netip predicates (15.4). Each is
// special-purpose and never a public webhook receiver.
var (
	// IPv4.
	sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10") // RFC 6598 CGNAT; Alibaba Cloud metadata 100.100.100.200, Tailscale
	ietfProtocol       = netip.MustParsePrefix("192.0.0.0/24")  // RFC 6890 IETF protocol assignments (DS-Lite, NAT64 discovery)
	benchmarking       = netip.MustParsePrefix("198.18.0.0/15") // RFC 2544 benchmarking
	reservedClassE     = netip.MustParsePrefix("240.0.0.0/4")   // reserved, includes 255.255.255.255 broadcast

	// IPv6 forms that carry an IPv4 address.
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")    // RFC 6052: IPv4 in the low 32 bits
	nat64Local     = netip.MustParsePrefix("64:ff9b:1::/48")  // RFC 8215 local-use NAT64; the operator picks where the IPv4 sits
	sixToFour      = netip.MustParsePrefix("2002::/16")       // RFC 3056: IPv4 in bits 16-48
	ipv4Compatible = netip.MustParsePrefix("::/96")           // deprecated ::a.b.c.d; :: and ::1 are caught before
	ipv4Translated = netip.MustParsePrefix("::ffff:0:0:0/96") // RFC 2765 SIIT ::ffff:0:a.b.c.d
	teredo         = netip.MustParsePrefix("2001::/32")       // RFC 4380: IPv4 server and obfuscated client inside
)

// refusedIP reports whether ip is in a range webhooks may not reach unless
// Config.AllowInternal is set (15.4): loopback, link-local (which holds the
// cloud metadata address 169.254.169.254), private (RFC 1918, fc00::/7),
// shared address space (100.64.0.0/10, which holds 100.100.100.200),
// 192.0.0.0/24, benchmarking (198.18.0.0/15), reserved (240.0.0.0/4),
// unspecified and "this network" (0.0.0.0/8), and multicast.
//
// An IPv6 address that carries an IPv4 one (IPv4-mapped ::ffff:a.b.c.d,
// IPv4-compatible ::a.b.c.d, IPv4-translated ::ffff:0:a.b.c.d, NAT64
// 64:ff9b::/96, 6to4 2002::/16) is judged by the IPv4 address inside, since
// a host or gateway may deliver it there.
// Local-use NAT64 (64:ff9b:1::/48) and Teredo (2001::/32) are refused whole:
// where the IPv4 address sits is up to the operator, or it is obfuscated.
func refusedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.WithZone("")
	if ip.Is4In6() {
		return refusedIPv4(ip.Unmap())
	}
	if ip.Is4() {
		return refusedIPv4(ip)
	}
	if ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsPrivate() ||
		ip.IsUnspecified() ||
		nat64Local.Contains(ip) ||
		teredo.Contains(ip) {
		return true
	}
	if v4, ok := embeddedIPv4(ip); ok {
		return refusedIPv4(v4)
	}
	return false
}

// refusedIPv4 is refusedIP for a plain IPv4 address.
func refusedIPv4(ip netip.Addr) bool {
	return ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsPrivate() ||
		ip.IsUnspecified() ||
		ip.As4()[0] == 0 ||
		sharedAddressSpace.Contains(ip) ||
		ietfProtocol.Contains(ip) ||
		benchmarking.Contains(ip) ||
		reservedClassE.Contains(ip)
}

// embeddedIPv4 returns the IPv4 address inside an IPv6 address of a form
// that carries one at a fixed place: NAT64 64:ff9b::/96, IPv4-compatible
// ::/96 and IPv4-translated ::ffff:0:0:0/96 (the low 32 bits), and 6to4
// 2002::/16 (bits 16-48). IPv4-mapped
// addresses are handled by the caller with Unmap.
func embeddedIPv4(ip netip.Addr) (netip.Addr, bool) {
	b := ip.As16()
	switch {
	case nat64WellKnown.Contains(ip), ipv4Compatible.Contains(ip), ipv4Translated.Contains(ip):
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
	case sixToFour.Contains(ip):
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), true
	}
	return netip.Addr{}, false
}

// dialControl runs after name resolution, on the address actually dialled,
// so a host name that resolves (or re-resolves) to a refused address is
// caught too.
func dialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errRefused
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || refusedIP(ip) {
		return errRefused
	}
	return nil
}

// newClient is the default delivery client. It does not follow redirects (a
// 3xx is a failed attempt) and ignores proxy settings, since a proxy would
// dial on hum's behalf where the address check cannot see it. Unless
// allowInternal is set, it refuses to connect to refusedIP addresses.
func newClient(allowInternal bool) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if !allowInternal {
		dialer.Control = dialControl
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// checkScheme enforces https at send time, so a row written before the
// policy changed, or by another path than the API, is refused too.
func checkScheme(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errRefused
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if allowHTTP {
			return nil
		}
	}
	return errRefused
}
