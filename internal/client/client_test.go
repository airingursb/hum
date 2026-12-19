package client_test

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func newClient(t *testing.T, srv *clienttest.Server) (*client.Client, *[]time.Duration) {
	t.Helper()
	c := client.New(srv.URL, clienttest.Key)
	var waits []time.Duration
	c.Sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	c.Backoff = func(retry int) time.Duration { return time.Duration(retry) * time.Millisecond }
	return c, &waits
}

func TestReadFile(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "hello\n"})
	defer srv.Close()
	c, _ := newClient(t, srv)

	f, err := c.ReadFile(context.Background(), client.ReadFileRequest{Path: "/hum/a.md"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.Exists || f.Content == nil || *f.Content != "hello\n" || f.Blob != clienttest.Blob("hello\n") || f.Seq != 1 {
		t.Fatalf("unexpected file: %+v", f)
	}
	if !strings.Contains(string(f.Raw), `"content":"hello\n"`) {
		t.Fatalf("raw body not kept: %s", f.Raw)
	}
	req := srv.Requests()[0]
	if req.Method != "GET" || req.Path != "/files" || req.IdempotencyKey != "" {
		t.Fatalf("unexpected request: %+v", req)
	}
}

func TestBatchGetMissingFile(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	c, _ := newClient(t, srv)

	res, err := c.BatchGetFiles(context.Background(), client.BatchGetRequest{
		Files: []client.BatchFile{{Path: "/hum/a.md"}, {Path: "/hum/missing.md"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 2 || !res.Files[0].Exists || res.Files[1].Exists {
		t.Fatalf("unexpected files: %+v", res.Files)
	}
	if k := srv.Requests()[0].IdempotencyKey; k != "" {
		t.Fatalf("read-only POST sent Idempotency-Key %q", k)
	}
}

func TestDraftLoop(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "v1\n"})
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	opened, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "t", Paths: []string{"/hum/"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if opened.Rev != 0 || opened.Base.Seq != 1 || opened.Base.Requested != "main" {
		t.Fatalf("unexpected draft: %+v", opened)
	}
	base := clienttest.Blob("v1\n")
	rev, err := c.WriteChanges(ctx, opened.DraftID, client.ChangesRequest{ExpectedRev: 0, Changes: []client.Change{
		{Path: "/hum/a.md", Op: "modify", BaseBlob: &base, ContentB64: client.InlineContent([]byte("v2\n"))},
	}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if rev.Rev != 1 || len(rev.Changed) != 1 || *rev.Changed[0].NewBlob != clienttest.Blob("v2\n") {
		t.Fatalf("unexpected revision: %+v", rev)
	}
	m, err := c.Merge(ctx, opened.DraftID, rev.Rev, "")
	if err != nil {
		t.Fatal(err)
	}
	if !m.Merged || m.Unchanged || m.Seq != 2 {
		t.Fatalf("unexpected merge: %+v", m)
	}
	if got, _ := srv.MainFile("/hum/a.md"); got != "v2\n" {
		t.Fatalf("main has %q", got)
	}

	keys := map[string]bool{}
	for _, r := range srv.Requests() {
		if r.Method == "POST" {
			if len(r.IdempotencyKey) != 26 {
				t.Fatalf("write %s without a ULID key: %q", r.Path, r.IdempotencyKey)
			}
			keys[r.IdempotencyKey] = true
		}
	}
	if len(keys) != 3 {
		t.Fatalf("want 3 distinct keys for 3 writes, got %v", keys)
	}
}

func TestErrorObjectDecoded(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)

	_, err := c.ReadFile(context.Background(), client.ReadFileRequest{Path: "/hum/nope.md"})
	e, ok := client.AsError(err)
	if !ok {
		t.Fatalf("want *client.Error, got %v", err)
	}
	if e.Code != apierr.NotFound || e.Status != 404 || e.ExitCode() != apierr.ExitNotFound ||
		len(e.Next) == 0 || e.RequestID != "req_test" || e.Local {
		t.Fatalf("unexpected error: %+v", e)
	}
	if len(srv.Requests()) != 1 {
		t.Fatalf("404 was retried: %d requests", len(srv.Requests()))
	}
}

func TestRetry503ReusesIdempotencyKey(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, waits := newClient(t, srv)
	srv.Fail("POST /drafts",
		clienttest.Failure{Status: 503, Code: apierr.Unavailable, RetryAfter: "2"},
		clienttest.Failure{Status: 503, Code: apierr.Unavailable})

	d, err := c.OpenDraft(context.Background(), client.OpenDraftRequest{Title: "t", Paths: []string{"/hum/"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	reqs := srv.Requests()
	if len(reqs) != 3 {
		t.Fatalf("want 3 attempts, got %d", len(reqs))
	}
	for _, r := range reqs {
		if r.IdempotencyKey != reqs[0].IdempotencyKey || r.Body != reqs[0].Body {
			t.Fatalf("retry changed key or body: %+v vs %+v", r, reqs[0])
		}
	}
	if len(*waits) != 2 || (*waits)[0] != 2*time.Second || (*waits)[1] != 2*time.Millisecond {
		t.Fatalf("want Retry-After then backoff, got %v", *waits)
	}
	if d.DraftID == "" {
		t.Fatal("no draft id")
	}
}

func TestRetryGivesUpAfterMaxRetries(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	f := clienttest.Failure{Status: 429, Code: apierr.RateLimited, RetryAfter: "1"}
	srv.Fail("GET /whoami", f, f, f, f, f)

	_, err := c.Whoami(context.Background())
	e, ok := client.AsError(err)
	if !ok || e.Code != apierr.RateLimited || e.ExitCode() != apierr.ExitRetry || e.Attempts != 4 {
		t.Fatalf("unexpected error: %+v", err)
	}
	if n := len(srv.Requests()); n != 1+client.DefaultMaxRetries {
		t.Fatalf("want %d attempts, got %d", 1+client.DefaultMaxRetries, n)
	}
}

func TestNoRetryOn4xx(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	c, _ := newClient(t, srv)
	srv.Fail("POST /drafts", clienttest.Failure{Status: 409, Code: apierr.DraftClosed})

	_, err := c.OpenDraft(context.Background(), client.OpenDraftRequest{Title: "t", Paths: []string{"/hum/"}}, "k1")
	e, ok := client.AsError(err)
	if !ok || e.Code != apierr.DraftClosed || e.ExitCode() != apierr.ExitNotFound {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := len(srv.Requests()); n != 1 {
		t.Fatalf("4xx was retried: %d requests", n)
	}
}

func TestUnknownCodeByStatus(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	srv.Fail("GET /whoami",
		clienttest.Failure{Status: 503, Code: "SOMETHING_NEW"},
		clienttest.Failure{Status: 418, Code: "ANOTHER_NEW"})

	_, err := c.Whoami(context.Background())
	e, ok := client.AsError(err)
	if !ok || e.Code != "ANOTHER_NEW" || e.ExitCode() != apierr.ExitUsage {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := len(srv.Requests()); n != 2 {
		t.Fatalf("want unknown 503 retried and unknown 418 not: %d requests", n)
	}
}

func TestInternalRetriedOnce(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	f := clienttest.Failure{Status: 500, Code: apierr.Internal}
	srv.Fail("GET /whoami", f, f, f)

	_, err := c.Whoami(context.Background())
	if e, ok := client.AsError(err); !ok || e.Code != apierr.Internal || e.ExitCode() != apierr.ExitOther {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := len(srv.Requests()); n != 2 {
		t.Fatalf("want INTERNAL retried once, got %d requests", n)
	}
}

func TestNonJSONErrorBody(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	f := clienttest.Failure{Status: 502, RawBody: "<html>bad gateway</html>"}
	srv.Fail("GET /whoami", f, f)

	_, err := c.Whoami(context.Background())
	e, ok := client.AsError(err)
	if !ok || !e.Local || e.Code != apierr.Internal || e.Status != 502 {
		t.Fatalf("unexpected error: %+v", err)
	}
}

func TestUnreachableServer(t *testing.T) {
	srv := clienttest.New(nil)
	url := srv.URL
	srv.Close()
	c := client.New(url, clienttest.Key)
	c.Sleep = func(context.Context, time.Duration) error { return nil }

	_, err := c.Whoami(context.Background())
	e, ok := client.AsError(err)
	if !ok || !e.Local || e.Code != apierr.Unavailable || e.ExitCode() != apierr.ExitRetry || e.Attempts != 4 {
		t.Fatalf("unexpected error: %+v", err)
	}
}

func TestULID(t *testing.T) {
	a, b := client.NewULID(), client.NewULID()
	if len(a) != 26 || a == b {
		t.Fatalf("bad ULIDs %q %q", a, b)
	}
	for _, r := range a {
		if !strings.ContainsRune("0123456789ABCDEFGHJKMNPQRSTVWXYZ", r) {
			t.Fatalf("ULID %q has %q", a, r)
		}
	}
	if _, err := base64.StdEncoding.DecodeString(*client.InlineContent([]byte("x"))); err != nil {
		t.Fatal(err)
	}
}
