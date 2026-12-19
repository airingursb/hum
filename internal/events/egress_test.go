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
