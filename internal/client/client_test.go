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

func TestHistoryDiffChangesetActive(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "one\n"})
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "edit a", Paths: []string{"/hum/"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	base := clienttest.Blob("one\n")
	if _, err := c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: 0, Changes: []client.Change{
		{Path: "/hum/a.md", Op: "modify", BaseBlob: &base, ContentB64: client.InlineContent([]byte("two\n"))}}}, ""); err != nil {
		t.Fatal(err)
	}
	act, err := c.ActiveChanges(ctx, []string{"/hum/a.md", "/hum/b.md"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(act.Items) != 2 || act.Items[0].How != "modified" || act.Items[1].How != "declared" {
		t.Fatalf("unexpected hints: %+v", act.Items)
	}
	if q := srv.Requests()[len(srv.Requests())-1].Query; !strings.Contains(q, "paths=%2Fhum%2Fa.md%2C%2Fhum%2Fb.md") {
		t.Fatalf("paths not sent comma separated: %s", q)
	}
	if _, err := c.Merge(ctx, d.DraftID, 1, ""); err != nil {
		t.Fatal(err)
	}

	h, err := c.History(ctx, client.HistoryRequest{Path: "/hum/a.md", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Entries) != 2 || h.Entries[0].Seq != 2 || h.Entries[0].Op != "modify" || h.Entries[1].Op != "add" {
		t.Fatalf("unexpected history: %+v", h.Entries)
	}
	df, err := c.Diff(ctx, client.DiffRequest{From: "main@1", To: "main@2", Prefix: "/hum/"})
	if err != nil {
		t.Fatal(err)
	}
	if len(df.Entries) != 1 || df.Entries[0].Op != "modify" || *df.Entries[0].NewBlob != clienttest.Blob("two\n") {
		t.Fatalf("unexpected diff: %+v", df)
	}
	cs, err := c.Changeset(ctx, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if cs.Seq != 2 || cs.FileCount != 1 || cs.Files[0].Path != "/hum/a.md" || cs.By.Author == "" {
		t.Fatalf("unexpected changeset: %+v", cs)
	}
	if _, err := c.Changeset(ctx, 9, "main"); err == nil {
		t.Fatal("missing changeset gave no error")
	}
}

func TestRebaseConflictResolve(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "one\n"})
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()
	base := clienttest.Blob("one\n")
	edit := func(id string, rev int, content string) {
		t.Helper()
		if _, err := c.WriteChanges(ctx, id, client.ChangesRequest{ExpectedRev: rev, Changes: []client.Change{
			{Path: "/hum/a.md", Op: "modify", BaseBlob: &base, ContentB64: client.InlineContent([]byte(content))}}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	mine, _ := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "mine", Paths: []string{"/hum/"}}, "")
	other, _ := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "other", Paths: []string{"/hum/"}}, "")
	edit(mine.DraftID, 0, "mine\n")
	edit(other.DraftID, 0, "other\n")
	if _, err := c.Merge(ctx, other.DraftID, 1, ""); err != nil {
		t.Fatal(err)
	}

	_, err := c.Rebase(ctx, mine.DraftID, client.RebaseRequest{ExpectedRev: 1}, "")
	e, ok := client.AsError(err)
	if !ok || e.Code != apierr.MergeConflict || len(e.Next) == 0 || !strings.Contains(e.Next[0], mine.DraftID) {
		t.Fatalf("want MERGE_CONFLICT with next, got %v", err)
	}
	cd, err := c.DraftConflicts(ctx, mine.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if cd.Rev != 2 || len(cd.Conflicts) != 1 || cd.Conflicts[0].Path != "/hum/a.md" || len(cd.Conflicts[0].Resolve) != 3 {
		t.Fatalf("unexpected conflicts: %+v", cd)
	}
	res, err := c.Resolve(ctx, mine.DraftID, client.ResolveRequest{ExpectedRev: 2, Resolutions: []client.Resolution{
		{Path: "/hum/a.md", Take: "content", ContentB64: client.InlineContent([]byte("both\n"))}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Rev != 3 || res.State != "open" {
		t.Fatalf("unexpected resolve result: %+v", res)
	}
	df, err := c.DraftDiff(ctx, mine.DraftID, client.DraftDiffRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if df.From != "main@2" || len(df.Entries) != 1 || *df.Entries[0].NewBlob != clienttest.Blob("both\n") {
		t.Fatalf("unexpected draft diff: %+v", df)
	}
	if _, err := c.Merge(ctx, mine.DraftID, 3, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := srv.MainFile("/hum/a.md"); got != "both\n" {
		t.Fatalf("main has %q", got)
	}
}
