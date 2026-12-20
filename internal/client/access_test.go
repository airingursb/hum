package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestTree(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a", "/hum/docs/b.md": "bb", "/other/c": "c"})
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	tr, err := c.Tree(ctx, client.TreeRequest{Path: "/hum/"})
	if err != nil {
		t.Fatal(err)
	}
	internal := clienttest.LevelInternal
	if tr.Path != "/hum/" || tr.Ref != "main" || tr.Seq != srv.Seq() || tr.NextCursor != nil || len(tr.Entries) != 2 ||
		!reflect.DeepEqual(tr.Entries[0], client.TreeEntry{Name: "a.md", Type: "file", Mode: "file", Blob: clienttest.Blob("a"), Size: 1, Level: &internal}) ||
		tr.Entries[1].Name != "docs" || tr.Entries[1].Type != "dir" {
		t.Fatalf("tree: %+v", tr)
	}
	if !json.Valid(tr.Raw) || !strings.Contains(string(tr.Raw), `"entries"`) {
		t.Fatalf("raw: %s", tr.Raw)
	}
	if q := srv.Requests()[0].Query; q != "path=%2Fhum%2F" {
		t.Fatalf("query with defaults = %q", q)
	}

	// Every option goes into the query; zero values are left out.
	if _, err := c.Tree(ctx, client.TreeRequest{Path: "/hum/", Ref: "main@1", Depth: 3, Cursor: "cur 1", Limit: 50}); err != nil {
		t.Fatal(err)
	}
	if q := srv.Requests()[1].Query; q != "cursor=cur+1&depth=3&limit=50&path=%2Fhum%2F&ref=main%401" {
		t.Fatalf("query = %q", q)
	}

	_, err = c.Tree(ctx, client.TreeRequest{Path: "/nope/"})
	if e, ok := client.AsError(err); !ok || e.Code != apierr.NotFound || e.Status != 404 || e.Local {
		t.Fatalf("missing dir: %v", err)
	}
	_, err = c.Tree(ctx, client.TreeRequest{Path: "/hum"})
	if e, ok := client.AsError(err); !ok || e.Code != apierr.InvalidPath {
		t.Fatalf("not a dir: %v", err)
	}
}

func TestGetDraft(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "edit a", Paths: []string{"/hum/a.md"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	base, content := clienttest.Blob("a"), "YWE="
	if _, err := c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: 0,
		Changes: []client.Change{{Path: "/hum/a.md", Op: "modify", BaseBlob: &base, ContentB64: &content}}}, ""); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetDraft(ctx, d.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DraftID != d.DraftID || got.State != "open" || got.Rev != 1 || got.Title == nil || *got.Title != "edit a" ||
		got.Base.Ref != "main" || len(got.Files) != 1 || got.Files[0].Path != "/hum/a.md" || got.Files[0].Op != "modify" ||
		got.ClosedAt != nil || !json.Valid(got.Raw) {
		t.Fatalf("draft: %+v", got)
	}
	last := srv.Requests()[len(srv.Requests())-1]
	if last.Method != "GET" || last.Path != "/drafts/"+d.DraftID || last.IdempotencyKey != "" || last.Body != "" {
		t.Fatalf("request: %+v", last)
	}

	_, err = c.GetDraft(ctx, "d_unknown")
	if e, ok := client.AsError(err); !ok || e.Code != apierr.NotFound || e.ExitCode() != apierr.ExitNotFound {
		t.Fatalf("unknown draft: %v", err)
	}
	// The id is one path segment, escaped.
	_, _ = c.GetDraft(ctx, "a/b")
	if p := srv.Requests()[len(srv.Requests())-1].Path; p != "/drafts/a/b" && p != "/drafts/a%2Fb" {
		t.Fatalf("escaped path = %q", p)
	}
}

func TestErrorStringAndObject(t *testing.T) {
	e := &client.Error{Status: 409, Code: apierr.MergeConflict, Message: "2 conflicts"}
	if s := e.Error(); s != "MERGE_CONFLICT (HTTP 409): 2 conflicts" {
		t.Fatalf("Error() = %q", s)
	}
	local := &client.Error{Code: apierr.Unavailable, Message: "cannot reach x", Local: true}
	if s := local.Error(); s != "UNAVAILABLE: cannot reach x" {
		t.Fatalf("local Error() = %q", s)
	}
	var err error = e
	if ce, ok := client.AsError(err); !ok || ce != e {
		t.Fatal("AsError")
	}
	if ce, ok := client.AsError(errors.New("x")); ok || ce != nil {
		t.Fatal("AsError on a plain error")
	}

	// Without Raw, Object builds the 9.7 object with next [] and details {}.
	b, _ := json.Marshal(local.Object())
	if string(b) != `{"code":"UNAVAILABLE","message":"cannot reach x","next":[],"details":{},"retryable":false}` {
		t.Fatalf("built object: %s", b)
	}
	full := &client.Error{Code: apierr.RevMismatch, Message: "m", Next: []string{"hum draft show d_1"},
		Details: json.RawMessage(`{"current":3}`), RequestID: "req_1", Retryable: true}
	b, _ = json.Marshal(full.Object())
	if string(b) != `{"code":"REV_MISMATCH","message":"m","next":["hum draft show d_1"],"details":{"current":3},"request_id":"req_1","retryable":true}` {
		t.Fatalf("full object: %s", b)
	}
	// With Raw, the server's object is returned unchanged.
	raw := json.RawMessage(`{"code":"X","message":"y","extra":1}`)
	b, _ = json.Marshal((&client.Error{Code: "X", Raw: raw}).Object())
	if string(b) != string(raw) {
		t.Fatalf("raw object: %s", b)
	}

	// From a real server answer, Raw holds the error member as sent.
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	_, err = c.GetDraft(context.Background(), "d_gone")
	ce, _ := client.AsError(err)
	if ce == nil || len(ce.Raw) == 0 {
		t.Fatalf("no raw: %v", err)
	}
	b, _ = json.Marshal(ce.Object())
	if string(b) != string(ce.Raw) || !strings.Contains(string(b), `"code":"NOT_FOUND"`) {
		t.Fatalf("server object: %s", b)
	}
}

// rawServer answers every request with status and body as is.
func rawServer(t *testing.T, status int, body string, hdr ...string) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i+1 < len(hdr); i += 2 {
			w.Header().Set(hdr[i], hdr[i+1])
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, clienttest.Key)
	c.MaxRetries = 0
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	return c
}

// A non-2xx answer without a hum error object (a proxy page) gets a code
// from its status (codeForStatus).
func TestCodeForStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   apierr.Code
	}{
		{400, apierr.InvalidArgument},
		{401, apierr.Unauthenticated},
		{403, apierr.InvalidArgument},
		{404, apierr.NotFound},
		{405, apierr.InvalidArgument},
		{409, apierr.InvalidArgument},
		{413, apierr.InvalidArgument},
		{429, apierr.RateLimited},
		{499, apierr.InvalidArgument},
		{500, apierr.Internal},
		{502, apierr.Internal},
		{503, apierr.Unavailable},
		{504, apierr.Internal},
		{302, apierr.Internal},
	} {
		c := rawServer(t, tc.status, "<html>proxy</html>", "X-Request-Id", "req_proxy")
		_, err := c.Whoami(context.Background())
		e, ok := client.AsError(err)
		if !ok || e.Code != tc.code || e.Status != tc.status || !e.Local || e.Raw != nil {
			t.Errorf("%d: %+v", tc.status, err)
			continue
		}
		if e.Retryable != apierr.Specs[tc.code].Retryable {
			t.Errorf("%d: retryable %v, want %v", tc.status, e.Retryable, apierr.Specs[tc.code].Retryable)
		}
		if e.RequestID != "req_proxy" || !strings.Contains(e.Message, "<html>proxy</html>") {
			t.Errorf("%d: request id %q, message %q", tc.status, e.RequestID, e.Message)
		}
	}
	// An empty body and a JSON body without a code are also "no object".
	for _, body := range []string{"", "  ", `{"error":{}}`, `{"error":"x"}`, `{"message":"no"}`} {
		_, err := rawServer(t, 404, body).Whoami(context.Background())
		if e, ok := client.AsError(err); !ok || e.Code != apierr.NotFound || !e.Local {
			t.Errorf("body %q: %+v", body, err)
		}
	}
	_, err := rawServer(t, 404, "").Whoami(context.Background())
	if e, _ := client.AsError(err); e == nil || !strings.Contains(e.Message, "(empty body)") {
		t.Errorf("empty body message: %v", err)
	}
}

// A long non-JSON body is cut in the message without splitting a character.
func TestErrorSnippetKeepsUTF8(t *testing.T) {
	body := strings.Repeat("网", 100) // 300 bytes
	_, err := rawServer(t, 502, body).Whoami(context.Background())
	e, ok := client.AsError(err)
	if !ok || !strings.HasSuffix(e.Message, "...") {
		t.Fatalf("not cut: %v", err)
	}
	if !utf8.ValidString(e.Message) {
		t.Fatalf("message is not valid UTF-8: %q", e.Message)
	}
	short := strings.Repeat("网", 10)
	_, err = rawServer(t, 502, short).Whoami(context.Background())
	if e, _ := client.AsError(err); e == nil || !strings.HasSuffix(e.Message, short) {
		t.Fatalf("short body: %v", err)
	}
}
