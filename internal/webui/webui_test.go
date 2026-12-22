package webui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func get(t *testing.T, h http.Handler, method, target string) (*http.Response, string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	res := w.Result()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func TestBuiltUI(t *testing.T) {
	h := newHandler(fstest.MapFS{
		"index.html":      {Data: []byte("<!doctype html><div id=root></div>")},
		"assets/app-1.js": {Data: []byte("console.log(1)")},
		"favicon.svg":     {Data: []byte("<svg/>")},
	})
	for _, p := range []string{"/", "/drafts", "/tree/hum/docs/a.md", "/drafts/d_01ABC"} {
		res, body := get(t, h, "GET", p)
		if res.StatusCode != 200 || !strings.Contains(body, "id=root") {
			t.Fatalf("%s: %d %q, want index.html", p, res.StatusCode, body)
		}
		if res.Header.Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: Cache-Control %q", p, res.Header.Get("Cache-Control"))
		}
		if !strings.Contains(res.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("%s: no CSP", p)
		}
	}
	res, body := get(t, h, "GET", "/assets/app-1.js")
	if res.StatusCode != 200 || body != "console.log(1)" || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("asset: %d %q %q", res.StatusCode, body, res.Header.Get("Cache-Control"))
	}
	if res, _ := get(t, h, "GET", "/assets/missing.js"); res.StatusCode != 404 {
		t.Fatalf("missing asset: %d, want 404", res.StatusCode)
	}
	if res, _ := get(t, h, "GET", "/favicon.svg"); res.StatusCode != 200 {
		t.Fatalf("favicon: %d", res.StatusCode)
	}
	if res, _ := get(t, h, "GET", "/index.html"); res.StatusCode != 301 || res.Header.Get("Location") != "./" {
		t.Fatalf("/index.html: %d %q, want a redirect to ./", res.StatusCode, res.Header.Get("Location"))
	}
	if res, _ := get(t, h, "POST", "/drafts"); res.StatusCode != 405 {
		t.Fatalf("POST: %d, want 405", res.StatusCode)
	}
}

func TestNotBuilt(t *testing.T) {
	h := newHandler(fstest.MapFS{".keep": {}})
	res, body := get(t, h, "GET", "/anything")
	if res.StatusCode != 200 || !strings.Contains(body, "without the web UI") {
		t.Fatalf("%d %q", res.StatusCode, body)
	}
}
