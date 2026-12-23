package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

type result struct {
	code   int
	stdout string
	stderr string
}

// out decodes stdout as the one JSON object hum prints.
func (r result) out(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &m); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, r.stdout)
	}
	return m
}

func (r result) errCode(t *testing.T) string {
	t.Helper()
	m := r.out(t)
	if m["ok"] != false {
		t.Fatalf("want ok:false, got %s", r.stdout)
	}
	return m["error"].(map[string]any)["code"].(string)
}

type env map[string]string

// wdKey in an env is the working directory of the run, not a variable.
const wdKey = "\x00wd"

func run(t *testing.T, srv *clienttest.Server, e env, stdin string, args ...string) result {
	t.Helper()
	return runCtx(t, context.Background(), srv, e, stdin, args...)
}

func runCtx(t *testing.T, ctx context.Context, srv *clienttest.Server, e env, stdin string, args ...string) result {
	t.Helper()
	vars := map[string]string{"HOME": t.TempDir(), "HUM_KEY": clienttest.Key}
	if srv != nil {
		vars["HUM_SERVER"] = srv.URL
	}
	for k, v := range e {
		vars[k] = v
	}
	var stdout, stderr bytes.Buffer
	// Commands look for a workspace from the working directory; tests
	// start from an empty one (wdKey sets another), so a run inside a
	// checked-out workspace does not change what they see.
	wd := vars[wdKey]
	if wd == "" {
		wd = t.TempDir()
	}
	a := &app{
		wd:    wd,
		stdin: strings.NewReader(stdin), stdout: &stdout, stderr: &stderr,
		getenv: func(k string) string { return vars[k] },
		tune: func(c *client.Client) {
			c.Sleep = func(context.Context, time.Duration) error { return nil }
		},
		sleepFn: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
	code := a.run(ctx, args)
	return result{code, stdout.String(), stderr.String()}
}

func TestCat(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "line1\nline2\n"})
	defer srv.Close()

	r := run(t, srv, nil, "", "cat", "/hum/a.md")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	m := r.out(t)
	if m["ok"] != true || m["content"] != "line1\nline2\n" || m["blob"] != clienttest.Blob("line1\nline2\n") {
		t.Fatalf("unexpected output: %s", r.stdout)
	}
	if !strings.HasPrefix(r.stdout, `{"ok":true,"`) {
		t.Fatalf("ok should lead the object: %s", r.stdout)
	}

	r = run(t, srv, nil, "", "cat", "-H", "/hum/a.md")
	if r.code != 0 || r.stdout != "line1\nline2\n" {
		t.Fatalf("-H: exit %d, %q", r.code, r.stdout)
	}

	// flags after the path, and the ref and lines reach the server
	r = run(t, srv, nil, "", "cat", "/hum/a.md", "--ref", "main@1", "--lines", "1-1", "--no-hints")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	q := srv.Requests()[len(srv.Requests())-1].Query
	for _, want := range []string{"ref=main%401", "lines=1-1", "hints=false"} {
		if !strings.Contains(q, want) {
			t.Fatalf("query %q lacks %q", q, want)
		}
	}
}

func TestCatManyUsesBatchGet(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a", "/hum/b.md": "b"})
	defer srv.Close()

	r := run(t, srv, nil, "", "cat", "/hum/a.md", "/hum/b.md", "/hum/c.md")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	files := r.out(t)["files"].([]any)
	if len(files) != 3 || files[2].(map[string]any)["exists"] != false {
		t.Fatalf("unexpected files: %s", r.stdout)
	}
	if req := srv.Requests()[0]; req.Method != "POST" || req.Path != "/files:batchGet" {
		t.Fatalf("want batchGet, got %+v", req)
	}
}

func TestLs(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a", "/hum/docs/b.md": "bb"})
	defer srv.Close()

	r := run(t, srv, nil, "", "ls", "/hum")
	if r.code != 0 || len(r.out(t)["entries"].([]any)) != 2 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "ls", "/hum/", "--jsonl")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 2 || !strings.Contains(lines[1], `"name":"docs"`) {
		t.Fatalf("jsonl: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "ls", "-H", "/hum/")
	if r.code != 0 || !strings.Contains(r.stdout, "docs/") || !strings.Contains(r.stdout, "a.md") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
}

func TestDraftWriteSubmit(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/docs/a.md": "old\n"})
	defer srv.Close()

	r := run(t, srv, nil, "", "draft", "new", "update docs", "--paths", "/hum/docs/")
	if r.code != 0 {
		t.Fatalf("draft new: exit %d: %s", r.code, r.stdout)
	}
	id := r.out(t)["draft_id"].(string)
	e := env{"HUM_DRAFT": id}

	// add a new file from stdin
	r = run(t, srv, e, "new file\n", "write", "/hum/docs/b.md", "-m", "add b")
	if r.code != 0 || r.out(t)["rev"] != float64(1) {
		t.Fatalf("write add: exit %d: %s", r.code, r.stdout)
	}
	// modify an existing file from --from; base_blob comes from the draft view
	src := filepath.Join(t.TempDir(), "a.md")
	if err := os.WriteFile(src, []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r = run(t, srv, nil, "", "write", "/hum/docs/a.md", "--from", src, "--draft", id)
	if r.code != 0 {
		t.Fatalf("write modify: exit %d: %s", r.code, r.stdout)
	}
	changed := r.out(t)["changed"].([]any)[0].(map[string]any)
	if changed["op"] != "modify" || changed["base_blob"] != clienttest.Blob("old\n") {
		t.Fatalf("unexpected change: %s", r.stdout)
	}

	r = run(t, srv, nil, "", "draft", "show", id, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "rev 2") {
		t.Fatalf("draft show: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "submit", id)
	if r.code != 0 {
		t.Fatalf("submit: exit %d: %s", r.code, r.stdout)
	}
	m := r.out(t)
	if m["merged"] != true || m["unchanged"] != false || m["seq"] != float64(2) {
		t.Fatalf("unexpected merge: %s", r.stdout)
	}
	if got, _ := srv.MainFile("/hum/docs/a.md"); got != "new\n" {
		t.Fatalf("main a.md = %q", got)
	}
	if got, _ := srv.MainFile("/hum/docs/b.md"); got != "new file\n" {
		t.Fatalf("main b.md = %q", got)
	}
	// every write carried its own key
	for _, req := range srv.Requests() {
		if req.Method == "POST" && req.IdempotencyKey == "" {
			t.Fatalf("write without key: %+v", req)
		}
	}

	// submitting again: the draft is closed -> exit 5
	r = run(t, srv, nil, "", "submit", id, "--rev", "2")
	if r.code != apierr.ExitNotFound || r.errCode(t) != "DRAFT_CLOSED" {
		t.Fatalf("resubmit: exit %d: %s", r.code, r.stdout)
	}
}

func TestErrorExitCodes(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	r := run(t, srv, nil, "", "draft", "new", "t", "--paths", "/hum/")
	id := r.out(t)["draft_id"].(string)

	cases := []struct {
		name string
		args []string
		code string
		exit int
	}{
		{"not found", []string{"cat", "/hum/missing.md"}, "NOT_FOUND", apierr.ExitNotFound},
		{"stale rev", []string{"write", "/hum/x.md", "--draft", id, "--rev", "7"}, "REV_MISMATCH", apierr.ExitReread},
		{"stale base", []string{"write", "/hum/a.md", "--draft", id, "--base-blob", clienttest.Blob("other")}, "BASE_MISMATCH", apierr.ExitReread},
		{"forbidden path", []string{"draft", "new", "t", "--paths", "/elsewhere/"}, "PATH_FORBIDDEN", apierr.ExitAuth},
		{"out of draft scope", []string{"write", "/other/x.md", "--draft", id}, "OUT_OF_DRAFT_SCOPE", apierr.ExitAuth},
		{"usage", []string{"cat"}, "INVALID_ARGUMENT", apierr.ExitUsage},
		{"bad flag", []string{"ls", "--nope"}, "INVALID_ARGUMENT", apierr.ExitUsage},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := run(t, srv, nil, "x", c.args...)
			if r.code != c.exit || r.errCode(t) != c.code {
				t.Fatalf("want %s exit %d, got exit %d: %s", c.code, c.exit, r.code, r.stdout)
			}
			if next := r.out(t)["error"].(map[string]any)["next"].([]any); len(next) == 0 {
				t.Fatalf("error without next: %s", r.stdout)
			}
		})
	}

	srv.CanMerge = false
	r = run(t, srv, nil, "", "submit", id, "--rev", "1")
	if r.code != apierr.ExitAuth || r.errCode(t) != "MERGE_NOT_ALLOWED" {
		t.Fatalf("merge not allowed: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "cat", "-H", "/hum/missing.md")
	if r.code != apierr.ExitNotFound || !strings.HasPrefix(r.stdout, "error: NOT_FOUND") {
		t.Fatalf("-H error: exit %d: %s", r.code, r.stdout)
	}
}

func TestMissingConfig(t *testing.T) {
	r := run(t, nil, env{"HUM_KEY": ""}, "", "whoami")
	if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
		t.Fatalf("no server: exit %d: %s", r.code, r.stdout)
	}
	srv := clienttest.New(nil)
	defer srv.Close()
	r = run(t, srv, env{"HUM_KEY": ""}, "", "whoami")
	if r.code != apierr.ExitAuth || r.errCode(t) != "UNAUTHENTICATED" {
		t.Fatalf("no key: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, env{"HUM_KEY": "hum_wrong"}, "", "whoami")
	if r.code != apierr.ExitAuth || r.errCode(t) != "UNAUTHENTICATED" {
		t.Fatalf("wrong key: exit %d: %s", r.code, r.stdout)
	}
}

func TestSubmitRetries503WithSameKey(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	r := run(t, srv, nil, "", "draft", "new", "t", "--paths", "/hum/")
	id := r.out(t)["draft_id"].(string)
	r = run(t, srv, nil, "b", "write", "/hum/a.md", "--draft", id)
	if r.code != 0 {
		t.Fatalf("write: exit %d: %s", r.code, r.stdout)
	}

	srv.Fail("POST /drafts/"+id+"/merge",
		clienttest.Failure{Status: 503, Code: apierr.Unavailable, RetryAfter: "1"},
		clienttest.Failure{Status: 503, Code: apierr.Unavailable})
	r = run(t, srv, nil, "", "submit", id, "--idempotency-key", "sess-1:turn-2:1")
	if r.code != 0 || r.out(t)["merged"] != true {
		t.Fatalf("submit: exit %d: %s", r.code, r.stdout)
	}
	var keys []string
	for _, req := range srv.Requests() {
		if req.Path == "/drafts/"+id+"/merge" {
			keys = append(keys, req.IdempotencyKey)
		}
	}
	if len(keys) != 3 || keys[0] != "sess-1:turn-2:1" || keys[1] != keys[0] || keys[2] != keys[0] {
		t.Fatalf("want 3 merge attempts with the given key, got %v", keys)
	}
}

func TestNoRetryOn4xxAndRetriesExhausted(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()

	srv.Fail("GET /whoami", clienttest.Failure{Status: 403, Code: apierr.OpForbidden})
	r := run(t, srv, nil, "", "whoami")
	if r.code != apierr.ExitAuth || r.errCode(t) != "OP_FORBIDDEN" || len(srv.Requests()) != 1 {
		t.Fatalf("4xx: exit %d, %d requests: %s", r.code, len(srv.Requests()), r.stdout)
	}

	f := clienttest.Failure{Status: 429, Code: apierr.RateLimited}
	srv.Fail("GET /whoami", f, f, f, f)
	r = run(t, srv, nil, "", "whoami")
	if r.code != apierr.ExitRetry || r.errCode(t) != "RATE_LIMITED" || len(srv.Requests()) != 5 {
		t.Fatalf("429: exit %d, %d requests: %s", r.code, len(srv.Requests()), r.stdout)
	}
}

func TestWhoamiAndAbandon(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()

	r := run(t, srv, nil, "", "whoami", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "user:tester") {
		t.Fatalf("whoami: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "draft", "new", "t", "--paths", "/hum/")
	id := r.out(t)["draft_id"].(string)
	r = run(t, srv, nil, "", "abandon", id, "--reason", "not needed")
	if r.code != 0 || r.out(t)["state"] != "abandoned" {
		t.Fatalf("abandon: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "draft", "abandon", id)
	if r.code != apierr.ExitNotFound || r.errCode(t) != "DRAFT_CLOSED" {
		t.Fatalf("abandon again: exit %d: %s", r.code, r.stdout)
	}
}

func TestWriteTooLarge(t *testing.T) {
	// A sparse file one byte over the 2 GiB limit: refused before it is
	// read or anything is sent.
	big := filepath.Join(t.TempDir(), "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(client.MaxMultipartSize + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	r := run(t, nil, env{"HUM_SERVER": "http://127.0.0.1:1", "HUM_DRAFT": "d_x"}, "", "write", "/hum/big.bin", "--from", big)
	if r.code != apierr.ExitUsage || r.errCode(t) != "TOO_LARGE" || !strings.Contains(r.stdout, "2 GiB") {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
}

func TestWriteUploadsOverOneMB(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	r := run(t, srv, nil, "", "draft", "new", "big files", "--paths", "/hum/")
	id := r.out(t)["draft_id"].(string)
	data := strings.Repeat("0123456789", client.InlineContentLimit/10+50)
	file := filepath.Join(t.TempDir(), "big.txt")
	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	blob := clienttest.Blob(data)

	r = run(t, srv, env{"HUM_DRAFT": id}, "", "write", "/hum/big.txt", "--from", file, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, fmt.Sprintf("uploaded %d bytes as %s\n", len(data), blob)) ||
		!strings.Contains(r.stdout, "wrote /hum/big.txt to "+id+" (add), now rev 1") {
		t.Fatalf("write: exit %d: %s", r.code, r.stdout)
	}
	routes := func(from int) []string {
		var out []string
		for _, req := range srv.Requests()[from:] {
			out = append(out, req.Method+" "+strings.TrimPrefix(req.Path, "/drafts/"+id))
		}
		return out
	}
	if got := strings.Join(routes(1), ", "); got != "POST /uploads:check, PUT /uploads/"+blob+", GET , GET /files, POST /changes" {
		t.Fatalf("requests: %s", got)
	}
	reqs := srv.Requests()
	if last := reqs[len(reqs)-1]; !strings.Contains(last.Body, `"new_blob":"`+blob+`"`) || strings.Contains(last.Body, "content_b64") {
		t.Fatalf("changes body: %.300s", last.Body)
	}

	// The same content again, from stdin (spooled, then hashed): the draft
	// has it, so nothing is uploaded.
	n := len(srv.Requests())
	r = run(t, srv, env{"HUM_DRAFT": id}, data, "write", "/hum/copy.txt")
	if r.code != 0 || r.out(t)["rev"] != float64(2) {
		t.Fatalf("second write: exit %d: %s", r.code, r.stdout)
	}
	for _, got := range routes(n) {
		if strings.HasPrefix(got, "PUT ") {
			t.Fatalf("second write uploaded again: %v", routes(n))
		}
	}
	r = run(t, srv, nil, "", "cat", "/hum/copy.txt", "--ref", "draft/"+id)
	if r.code != 0 || r.out(t)["blob"] != blob {
		t.Fatalf("cat: exit %d: %.300s", r.code, r.stdout)
	}
}

// mcpSession runs "hum mcp" with args as an agent would: it sends the
// handshake and one hum_read of path on stdin, waits for the reply, then
// closes stdin. It returns the exit code, the tools/call result and stderr.
func mcpSession(t *testing.T, srv *clienttest.Server, path string, args ...string) (int, map[string]any, string) {
	t.Helper()
	vars := map[string]string{"HOME": t.TempDir(), "HUM_KEY": clienttest.Key}
	if srv != nil {
		vars["HUM_SERVER"] = srv.URL
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer
	a := &app{stdin: inR, stdout: outW, stderr: &stderr, getenv: func(k string) string { return vars[k] }}
	done := make(chan int, 1)
	go func() {
		code := a.run(context.Background(), append([]string{"mcp"}, args...))
		outW.Close()
		done <- code
	}()

	lines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hum_read","arguments":{"path":"` + path + `"}}}`,
	}
	go func() {
		for _, l := range lines {
			fmt.Fprintln(inW, l)
		}
	}()
	var result map[string]any
	dec := json.NewDecoder(outR)
	for result == nil {
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("reading replies: %v; stderr: %s", err, stderr.String())
		}
		if m["id"] == float64(2) {
			result, _ = m["result"].(map[string]any)
			if result == nil {
				t.Fatalf("tool call failed: %v", m)
			}
		}
	}
	inW.Close()
	go io.Copy(io.Discard, outR)
	return <-done, result, stderr.String()
}

func TestMCPAgainstHumd(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "from humd\n"})
	defer srv.Close()
	code, res, stderr := mcpSession(t, srv, "/hum/a.md")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	sc, _ := res["structuredContent"].(map[string]any)
	if res["isError"] == true || sc["content"] != "from humd\n" {
		t.Fatalf("unexpected result: %v", res)
	}
	if reqs := srv.Requests(); len(reqs) != 1 || reqs[0].Path != "/files" {
		t.Fatalf("humd saw %+v", reqs)
	}
}

func TestMCPFake(t *testing.T) {
	code, res, stderr := mcpSession(t, nil, "/hum/README.md", "--fake")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	sc, _ := res["structuredContent"].(map[string]any)
	if !strings.Contains(fmt.Sprint(sc["content"]), "hum mcp --fake") {
		t.Fatalf("unexpected result: %v", res)
	}
}

func TestMCPNoServer(t *testing.T) {
	r := run(t, nil, nil, "", "mcp")
	if r.code != apierr.ExitUsage || r.stdout != "" {
		t.Fatalf("exit %d, stdout %q", r.code, r.stdout)
	}
	if !strings.Contains(r.stderr, `"code":"INVALID_ARGUMENT"`) || !strings.Contains(r.stderr, "HUM_SERVER") {
		t.Fatalf("stderr = %s", r.stderr)
	}
}

// uploads:check says the draft has content that is on main, the write then
// says BLOB_MISSING (#94 fixed in new_blob only): hum write uploads it and
// writes again, instead of failing.
func TestWriteUploadsAfterBlobMissing(t *testing.T) {
	data := strings.Repeat("on main ", client.InlineContentLimit/8+50)
	srv := clienttest.New(map[string]string{"/hum/old.txt": data})
	defer srv.Close()
	srv.SetBlobRule(clienttest.BlobsCheckArchived)
	id := run(t, srv, nil, "", "draft", "new", "again", "--paths", "/hum/").out(t)["draft_id"].(string)
	file := filepath.Join(t.TempDir(), "same.txt")
	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	blob := clienttest.Blob(data)
	r := run(t, srv, env{"HUM_DRAFT": id}, "", "write", "/hum/same.txt", "--from", file, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "uploaded "+fmt.Sprint(len(data))+" bytes as "+blob+" (uploads:check said") ||
		!strings.Contains(r.stdout, "now rev 1") {
		t.Fatalf("write: exit %d: %s", r.code, r.stdout)
	}
	if got := run(t, srv, nil, "", "cat", "/hum/same.txt", "--ref", "draft/"+id, "-H"); got.stdout != data {
		t.Fatalf("read back %d bytes", len(got.stdout))
	}
}

// failingReader gives its data, then an error.
type failingReader struct{ data *strings.Reader }

func (f failingReader) Read(p []byte) (int, error) {
	if f.data.Len() == 0 {
		return 0, errors.New("stdin went away")
	}
	return f.data.Read(p)
}

// Failing to read stdin is a usage error (exit 2); the spooled copy of
// what was read is removed.
func TestWriteStdinReadError(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	var stdout, stderr bytes.Buffer
	vars := map[string]string{"HOME": t.TempDir(), "HUM_KEY": clienttest.Key, "HUM_SERVER": "http://127.0.0.1:1", "HUM_DRAFT": "d_x"}
	a := &app{stdin: failingReader{strings.NewReader(strings.Repeat("x", client.InlineContentLimit+10))},
		stdout: &stdout, stderr: &stderr, getenv: func(k string) string { return vars[k] }}
	code := a.run(context.Background(), []string{"write", "/hum/x.bin"})
	r := result{code, stdout.String(), stderr.String()}
	if code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" || !strings.Contains(r.stdout, "stdin went away") {
		t.Fatalf("exit %d: %s", code, r.stdout)
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "hum-write-*")); len(left) != 0 {
		t.Fatalf("spooled copy left behind: %v", left)
	}
}
