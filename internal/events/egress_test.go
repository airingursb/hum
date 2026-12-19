package events

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRefusedIP(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1":        true,
		"127.8.9.10":       true,
		"::1":              true,
		"169.254.169.254":  true,
		"fe80::1":          true,
		"10.1.2.3":         true,
		"172.16.0.1":       true,
		"172.31.255.255":   true,
		"192.168.1.1":      true,
		"fd00::1":          true,
		"0.0.0.0":          true,
		"0.1.2.3":          true,
		"::":               true,
		"224.0.0.1":        true,
		"239.1.1.1":        true,
		"ff02::1":          true,
		"::ffff:10.0.0.1":  true, // IPv4-mapped private
		"::ffff:127.0.0.1": true,
		"8.8.8.8":          false,
		"172.32.0.1":       false,
		"1.1.1.1":          false,
		"2606:4700::1111":  false,
	} {
		if got := refusedIP(netip.MustParseAddr(addr)); got != want {
			t.Errorf("refusedIP(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestRefusedIPRanges(t *testing.T) {
	for addr, want := range map[string]bool{
		// Shared address space (RFC 6598): Alibaba Cloud metadata, Tailscale.
		"100.100.100.200": true,
		"100.64.0.1":      true,
		"100.127.255.255": true,
		"100.63.255.255":  false,
		"100.128.0.0":     false,
		// IETF protocol assignments, benchmarking, reserved, broadcast.
		"192.0.0.1":       true,
		"192.0.0.255":     true,
		"192.0.1.1":       false,
		"198.18.0.1":      true,
		"198.19.255.255":  true,
		"198.17.255.255":  false,
		"198.20.0.0":      false,
		"240.0.0.1":       true,
		"255.255.255.255": true,
		"239.255.255.255": true, // multicast, as before
		"223.255.255.255": false,
		// Local-use NAT64 and Teredo are refused whole.
		"64:ff9b:1::808:808":     true,
		"64:ff9b:1:ffff::1":      true,
		"2001::1":                true,
		"2001:0:4136:e378::1":    true,
		"2001:1::1":              false, // outside 2001::/32
		"2001:4860:4860::8888":   false,
		"fe80::1%eth0":           true, // zone does not hide link-local
		"2002::":                 true, // 6to4 of 0.0.0.0
		"::8.8.8.8":              false,
		"::0.0.0.2":              true,
		"64:ff9b::":              true, // NAT64 of 0.0.0.0
		"64:ff9b::ffff:ffff":     true, // NAT64 of 255.255.255.255
		"2002:ffff:ffff::1":      true, // 6to4 of 255.255.255.255
		"2002:c000:0201::1":      false,
		"64:ff9b::c000:201":      false, // NAT64 of 192.0.2.1 (TEST-NET, not refused)
		"::ffff:100.100.100.200": true,
		"::ffff:198.18.0.1":      true,
		"::ffff:240.0.0.1":       true,
		"64:ff9b::1:0:808:808":   false, // outside both 64:ff9b::/96 and 64:ff9b:1::/48
		"2606:4700:4700::1111":   false,
	} {
		if got := refusedIP(netip.MustParseAddr(addr)); got != want {
			t.Errorf("refusedIP(%s) = %v, want %v", addr, got, want)
		}
	}
}

// TestRefusedIPEmbedded checks each IPv6 form that carries an IPv4 address
// against refused and public IPv4 addresses.
func TestRefusedIPEmbedded(t *testing.T) {
	embed := map[string]func([4]byte) netip.Addr{
		"plain": netip.AddrFrom4,
		"mapped ::ffff:a.b.c.d": func(b [4]byte) netip.Addr {
			return netip.AddrFrom16([16]byte{10: 0xff, 11: 0xff, 12: b[0], 13: b[1], 14: b[2], 15: b[3]})
		},
		"compatible ::a.b.c.d": func(b [4]byte) netip.Addr {
			return netip.AddrFrom16([16]byte{12: b[0], 13: b[1], 14: b[2], 15: b[3]})
		},
		"translated ::ffff:0:a.b.c.d": func(b [4]byte) netip.Addr {
			return netip.AddrFrom16([16]byte{8: 0xff, 9: 0xff, 12: b[0], 13: b[1], 14: b[2], 15: b[3]})
		},
		"nat64 64:ff9b::/96": func(b [4]byte) netip.Addr {
			return netip.AddrFrom16([16]byte{0: 0x00, 1: 0x64, 2: 0xff, 3: 0x9b, 12: b[0], 13: b[1], 14: b[2], 15: b[3]})
		},
		"6to4 2002::/16": func(b [4]byte) netip.Addr {
			return netip.AddrFrom16([16]byte{0: 0x20, 1: 0x02, 2: b[0], 3: b[1], 4: b[2], 5: b[3], 15: 1})
		},
	}
	for v4, want := range map[string]bool{
		"169.254.169.254": true,
		"100.100.100.200": true,
		"127.0.0.1":       true,
		"10.0.0.1":        true,
		"172.16.0.1":      true,
		"192.168.0.1":     true,
		"192.0.0.170":     true,
		"198.18.0.1":      true,
		"240.0.0.1":       true,
		"224.0.0.1":       true,
		"0.1.2.3":         true,
		"8.8.8.8":         false,
		"1.1.1.1":         false,
	} {
		b := netip.MustParseAddr(v4).As4()
		for name, f := range embed {
			ip := f(b)
			if got := refusedIP(ip); got != want {
				t.Errorf("%s: refusedIP(%s) for %s = %v, want %v", name, ip, v4, got, want)
			}
		}
	}
}

// dialControl, which runs on the address actually dialled, refuses the
// embedded forms too and lets a public NAT64 address through.
func TestDialControlRefusesEmbedded(t *testing.T) {
	for _, addr := range []string{
		"[64:ff9b::a9fe:a9fe]:443",   // NAT64 of 169.254.169.254
		"[2002:a9fe:a9fe::1]:443",    // 6to4 of 169.254.169.254
		"[::a9fe:a9fe]:443",          // IPv4-compatible 169.254.169.254
		"[::ffff:6464:64c8]:443",     // IPv4-mapped 100.100.100.200
		"[2001:0:4136:e378::1]:443",  // Teredo
		"[64:ff9b:1::a9fe:a9fe]:443", // local-use NAT64
		"100.100.100.200:443",
	} {
		if err := dialControl("tcp", addr, nil); err != errRefused {
			t.Errorf("dialControl(%s) = %v, want refused", addr, err)
		}
	}
	if err := dialControl("tcp", "[64:ff9b::808:808]:443", nil); err != nil {
		t.Errorf("dialControl(NAT64 of 8.8.8.8) = %v", err)
	}
}

func TestCheckScheme(t *testing.T) {
	for _, c := range []struct {
		url       string
		allowHTTP bool
		ok        bool
	}{
		{"https://hooks.example.com/x", false, true},
		{"http://hooks.example.com/x", false, false},
		{"http://hooks.example.com/x", true, true},
		{"ftp://hooks.example.com/x", true, false},
		{"https:///nohost", false, false},
		{"::not a url", true, false},
	} {
		if err := checkScheme(c.url, c.allowHTTP); (err == nil) != c.ok {
			t.Errorf("checkScheme(%q, %v) = %v", c.url, c.allowHTTP, err)
		}
	}
}

// policyHook delivers one event to url with the given policy and returns the
// row.
func policyHook(t *testing.T, url string, tweak func(*Config)) Webhook {
	t.Helper()
	clk := newClock()
	m := NewMemStore(clk.Now)
	hookRow(m, "wh_1", url)
	appendMerged(m, "/a")
	d := newDispatcher(t, m, clk, tweak)
	if err := d.DeliverOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	h, _ := m.Webhook("wh_1")
	return h
}

func countingServer(t *testing.T, tls bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	var srv *httptest.Server
	if tls {
		srv = httptest.NewTLSServer(h)
	} else {
		srv = httptest.NewServer(h)
	}
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestInternalAddressRefusedByDefault(t *testing.T) {
	srv, hits := countingServer(t, false)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	for _, url := range []string{srv.URL, "http://localhost:" + port + "/hook"} {
		h := policyHook(t, url, func(c *Config) { c.AllowInternal = false })
		if hits.Load() != 0 {
			t.Fatalf("%s: request reached a loopback receiver", url)
		}
		if h.State != HookRetrying || h.LastStatus != 0 || h.LastError != "refused by policy" {
			t.Fatalf("%s: row = %+v", url, h)
		}
	}
	// With AllowInternal the same receiver is reached.
	if h := policyHook(t, srv.URL, nil); hits.Load() != 1 || h.Cursor != 1 {
		t.Fatalf("AllowInternal: row = %+v, hits %d", h, hits.Load())
	}
}

func TestHTTPRefusedAtSendTime(t *testing.T) {
	srv, hits := countingServer(t, false)
	h := policyHook(t, srv.URL, func(c *Config) { c.AllowHTTP = false })
	if hits.Load() != 0 || h.State != HookRetrying || h.LastError != "refused by policy" {
		t.Fatalf("row = %+v, hits %d", h, hits.Load())
	}
}

func TestTransportErrorsAreGeneric(t *testing.T) {
	// A closed port: the dial error ("connection refused") stays in the log.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + l.Addr().String() + "/hook"
	l.Close()
	if h := policyHook(t, closed, nil); h.LastError != "connection failed" || h.LastStatus != 0 {
		t.Fatalf("closed port: row = %+v", h)
	}

	// A TLS server whose certificate the client does not trust.
	srv, hits := countingServer(t, true)
	if h := policyHook(t, srv.URL, nil); h.LastError != "connection failed" || hits.Load() != 0 {
		t.Fatalf("bad certificate: row = %+v, hits %d", h, hits.Load())
	}
}
