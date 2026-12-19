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

// errConnect stands in for every other transport failure in last_error.
// GET /webhooks shows last_error to the hook's owner, and dial errors such
// as "connection refused" versus "no route to host" would tell them which
// ports answer on a host they could not reach themselves; the full error
// goes to the log only.
var errConnect = errors.New("connection failed")

// refusedIP reports whether ip is in a range webhooks may not reach unless
// Config.AllowInternal is set (15.4): loopback, link-local (which holds the
// cloud metadata address 169.254.169.254), private (RFC 1918, fc00::/7),
// unspecified and "this network" (0.0.0.0/8), and multicast.
func refusedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return !ip.IsValid() ||
		ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsPrivate() ||
		ip.IsUnspecified() ||
		(ip.Is4() && ip.As4()[0] == 0)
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
