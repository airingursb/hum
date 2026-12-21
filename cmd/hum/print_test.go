package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

func bufApp() (*app, *bytes.Buffer) {
	var out bytes.Buffer
	return &app{stdout: &out, stderr: &out}, &out
}

func sp(s string) *string { return &s }

// cannedServer answers "METHOD /api/v1/path" with a fixed JSON body.
func cannedServer(t *testing.T, routes map[string]string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":{"code":"NOT_FOUND","message":"no","next":[],"details":{},"retryable":false}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestPrintFile(t *testing.T) {
	dl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/big" {
			_, _ = w.Write([]byte("big content\n"))
			return
		}
		w.WriteHeader(403)
	}))
	defer dl.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	goneURL := gone.URL
	gone.Close()

	for _, tc := range []struct {
		name string
		f    client.FileResult
		want string
		code apierr.Code // "" = no error
	}{
		{"ranges", client.FileResult{Path: "/hum/a.md", Content: sp("ignored"),
			Ranges: []client.LineSlice{{From: 1, To: 1, Text: "line1\n"}, {From: 3, To: 4, Text: "line3\nline4\n"}}}, "line1\nline3\nline4\n", ""},
		{"empty ranges", client.FileResult{Path: "/hum/a.md", Ranges: []client.LineSlice{}}, "", ""},
		{"text", client.FileResult{Path: "/hum/a.md", Content: sp("héllo\nno newline")}, "héllo\nno newline", ""},
		{"empty text", client.FileResult{Path: "/hum/a.md", Content: sp("")}, "", ""},
		{"binary", client.FileResult{Path: "/hum/a.bin", ContentB64: sp(base64.StdEncoding.EncodeToString([]byte{0, 1, 0xff, '\n'}))}, "\x00\x01\xff\n", ""},
		{"bad base64", client.FileResult{Path: "/hum/a.bin", ContentB64: sp("!!")}, "", apierr.Internal},
		{"download", client.FileResult{Path: "/hum/big", DownloadURL: dl.URL + "/big"}, "big content\n", ""},
		{"download refused", client.FileResult{Path: "/hum/big", DownloadURL: dl.URL + "/expired"}, "", apierr.Unavailable},
		{"download unreachable", client.FileResult{Path: "/hum/big", DownloadURL: goneURL + "/big"}, "", apierr.Unavailable},
		{"bad download url", client.FileResult{Path: "/hum/big", DownloadURL: "://x"}, "", apierr.Internal},
		{"nothing", client.FileResult{Path: "/hum/a.md"}, "", ""},
	} {
		a, out := bufApp()
		err := a.printFile(context.Background(), &tc.f)
		if out.String() != tc.want {
			t.Errorf("%s: printed %q, want %q", tc.name, out.String(), tc.want)
		}
		if tc.code == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		e, ok := client.AsError(err)
		if !ok || e.Code != tc.code || !e.Local {
			t.Errorf("%s: error %v, want %s", tc.name, err, tc.code)
			continue
		}
		if tc.code == apierr.Unavailable && (len(e.Next) != 1 || e.Next[0] != "hum cat "+tc.f.Path) {
			t.Errorf("%s: next %v", tc.name, e.Next)
		}
	}
}

// hum cat prints the server's object by default and the bytes with -H.
func TestCatJSONAndHuman(t *testing.T) {
	url := cannedServer(t, map[string]string{
		"GET /api/v1/files": `{"path":"/hum/a.md","exists":true,"blob":"sha256:` + strings.Repeat("0", 64) + `","is_text":true,` +
			`"ranges":[{"from":2,"to":2,"text":"two\n"}],"ref":"main","seq":3,"active_changes":[]}`,
		"POST /api/v1/files:batchGet": `{"ref":"main","seq":3,"files":[` +
			`{"path":"/hum/a.bin","exists":true,"content_b64":"AAE="},{"path":"/hum/none","exists":false}]}`,
	})
	e := env{"HUM_SERVER": url}

	r := run(t, nil, e, "", "cat", "/hum/a.md", "--lines", "2-2")
	m := r.out(t)
	if r.code != 0 || m["ok"] != true || m["ranges"].([]any)[0].(map[string]any)["text"] != "two\n" || m["seq"] != float64(3) {
		t.Fatalf("json: %d %s", r.code, r.stdout)
	}
	if r = run(t, nil, e, "", "cat", "-H", "/hum/a.md", "--lines", "2-2"); r.code != 0 || r.stdout != "two\n" {
		t.Fatalf("-H: %d %q", r.code, r.stdout)
	}

	r = run(t, nil, e, "", "cat", "/hum/a.bin", "/hum/none")
	if m := r.out(t); r.code != 0 || len(m["files"].([]any)) != 2 {
		t.Fatalf("batch json: %d %s", r.code, r.stdout)
	}
	r = run(t, nil, e, "", "cat", "-H", "/hum/a.bin", "/hum/none")
	if want := "==> /hum/a.bin <==\n\x00\x01==> /hum/none <==\n(does not exist)\n"; r.code != 0 || r.stdout != want {
		t.Fatalf("batch -H: %d %q, want %q", r.code, r.stdout, want)
	}
}

func TestPrintActive(t *testing.T) {
	a, out := bufApp()
	a.printActive(nil)
	a.printActive([]client.ActiveChange{})
	if out.Len() != 0 {
		t.Fatalf("no active changes printed %q", out.String())
	}
	a.printActive([]client.ActiveChange{
		{Path: "/hum/a.go", DraftID: "d_1", Owner: "user:bob", How: "modified", Title: sp("fix merge")},
		{Path: "/hum/docs/", DraftID: "d_2", Owner: "agent:x", How: "declared"},
	})
	want := "also being changed by other drafts:\n" +
		"  /hum/a.go  d_1 by user:bob (modified) fix merge\n" +
		"  /hum/docs/  d_2 by agent:x (declared)\n"
	if out.String() != want {
		t.Fatalf("got %q\nwant %q", out.String(), want)
	}
}

// hum draft new: JSON keeps active_changes as sent; -H lists them.
func TestDraftNewActiveChanges(t *testing.T) {
	url := cannedServer(t, map[string]string{
		"POST /api/v1/drafts": `{"draft_id":"d_01JFR2K9Q8AB3CD4EF5GH6JK7M","ref":"main","state":"open","rev":0,` +
			`"base":{"ref":"main","seq":12,"requested":"main","stacked_on":null,"stacked_on_rev":null},"paths":["/hum/a.go"],` +
			`"expires_at":"2027-01-02T10:00:00Z","active_changes":[{"path":"/hum/a.go","draft_id":"d_01JFQ8AAAAAAAAAAAAAAAAAAAA",` +
			`"owner":"user:peer1","how":"modified","title":"other fix","last_active_at":"2026-12-19T10:00:00Z","expires_at":"2026-12-19T11:00:00Z"}]}`,
	})
	e := env{"HUM_SERVER": url}
	r := run(t, nil, e, "", "draft", "new", "edit a", "--paths", "/hum/a.go")
	m := r.out(t)
	if r.code != 0 || m["ok"] != true || len(m["active_changes"].([]any)) != 1 {
		t.Fatalf("json: %d %s %s", r.code, r.stdout, r.stderr)
	}
	r = run(t, nil, e, "", "draft", "new", "-H", "edit a", "--paths", "/hum/a.go")
	want := "opened d_01JFR2K9Q8AB3CD4EF5GH6JK7M on main@12 (rev 0)\n" +
		"paths:   /hum/a.go\n" +
		"expires: 2027-01-02T10:00:00Z\n" +
		"also being changed by other drafts:\n" +
		"  /hum/a.go  d_01JFQ8AAAAAAAAAAAAAAAAAAAA by user:peer1 (modified) other fix\n"
	if r.code != 0 || r.stdout != want {
		t.Fatalf("-H: %d %q\nwant %q\n%s", r.code, r.stdout, want, r.stderr)
	}
}

func TestPrintSide(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"", ""},
		{"one", "  draft:\n    | one\n"},
		{"one\n", "  draft:\n    | one\n"},
		{"one\ntwo\n", "  draft:\n    | one\n    | two\n"},
		{"one\n\nthree", "  draft:\n    | one\n    | \n    | three\n"},
		{"\n", "  draft:\n    | \n"},
	} {
		a, out := bufApp()
		printSide(a, "draft", tc.text)
		if out.String() != tc.want {
			t.Errorf("printSide(%q) = %q, want %q", tc.text, out.String(), tc.want)
		}
	}
}

func TestParentDir(t *testing.T) {
	for in, want := range map[string]string{
		"/hum/a.md":       "/hum/",
		"/hum/docs/a.md":  "/hum/docs/",
		"/hum/docs/":      "/hum/",
		"/hum":            "/",
		"/hum/":           "/",
		"/":               "/",
		"":                "/",
		"a.md":            "/",
		"/hum/a b/c d.md": "/hum/a b/",
	} {
		if got := parentDir(in); got != want {
			t.Errorf("parentDir(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExpandTilde(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "home", "u")
	env := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	for in, want := range map[string]string{
		"~":            home,
		"~/":           home,
		"~/.hum/key":   filepath.Join(home, ".hum", "key"),
		"~other/x":     "~other/x",
		"/etc/~/x":     "/etc/~/x",
		"rel/~/x":      "rel/~/x",
		"":             "",
		"/abs/key":     "/abs/key",
		"~~/x":         "~~/x",
		"key~":         "key~",
		"~/../outside": filepath.Join(home, "..", "outside"),
	} {
		if got := expandTilde(in, env); got != want {
			t.Errorf("expandTilde(%q) = %q, want %q", in, got, want)
		}
	}
	// No HOME in the environment: the OS home directory.
	osHome, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory:", err)
	}
	if got := expandTilde("~/k", func(string) string { return "" }); got != filepath.Join(osHome, "k") {
		t.Errorf("without HOME: %q, want %q", got, filepath.Join(osHome, "k"))
	}
}
