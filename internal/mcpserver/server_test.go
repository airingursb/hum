package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// humd starts clienttest's fake humd and an HTTP backend on it whose
// retries do not sleep.
func humd(t *testing.T, files map[string]string) (*clienttest.Server, *HTTP) {
	t.Helper()
	srv := clienttest.New(files)
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, clienttest.Key)
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	return srv, NewHTTP(c)
}

// connect runs the MCP server on b over the SDK's in-memory transport.
func connect(t *testing.T, b Backend) *mcp.ClientSession {
	t.Helper()
	return connectWith(t, b, &Options{KeyPrefix: "test"})
}

func connectWith(t *testing.T, b Backend, opts *Options) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := New(b, opts).Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// call runs a tool and decodes its structured output into out. It fails the
// test if the tool reported an error.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) {
	t.Helper()
	res := callRaw(t, cs, name, args)
	if res.IsError {
		t.Fatalf("%s: tool error: %s", name, text(res))
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("%s: decode %s: %v", name, raw, err)
	}
}

func callRaw(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

// toolErr runs a tool that must fail and returns its error object.
func toolErr(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (Error, string) {
	t.Helper()
	res := callRaw(t, cs, name, args)
	if !res.IsError {
		t.Fatalf("%s succeeded, want an error: %s", name, text(res))
	}
	var body struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal([]byte(text(res)), &body); err != nil {
		t.Fatalf("decode error body %q: %v", text(res), err)
	}
	var e Error
	if err := json.Unmarshal(body.Error, &e); err != nil {
		t.Fatal(err)
	}
	return e, string(body.Error)
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// writes returns the write requests humd saw, in order.
func writes(srv *clienttest.Server) []clienttest.Request {
	var out []clienttest.Request
	for _, r := range srv.Requests() {
		if r.Method == "POST" && r.Path != "/files:batchGet" {
			out = append(out, r)
		}
	}
	return out
}

func TestListTools(t *testing.T) {
	_, b := humd(t, nil)
	res, err := connect(t, b).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, tool := range res.Tools {
		got[tool.Name] = true
		if tool.InputSchema == nil {
			t.Errorf("%s has no input schema", tool.Name)
		}
	}
	for _, want := range []string{"hum_read", "hum_read_many", "hum_list", "hum_log", "hum_diff", "hum_show",
		"hum_active", "hum_draft_open", "hum_draft_status", "hum_write", "hum_delete", "hum_submit", "hum_sync",
		"hum_resolve", "hum_abandon"} {
		if !got[want] {
			t.Errorf("missing tool %s", want)
		}
	}
}

// TestReadDraftWriteSubmit is acceptance item 15 against the fake humd: read
// a file, open a draft, write without base_blob (the session remembers what
// it read), write again on top of that, submit, and see the change on main.
func TestReadDraftWriteSubmit(t *testing.T) {
	srv, b := humd(t, map[string]string{"/hum/README.md": "hello\n"})
	cs := connect(t, b)

	var f client.FileResponse
	call(t, cs, "hum_read", map[string]any{"path": "/hum/README.md"}, &f)
	if f.Content == nil || *f.Content != "hello\n" || f.Blob != clienttest.Blob("hello\n") || f.Seq != 1 {
		t.Fatalf("read = %+v", f)
	}

	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "update readme", "paths": []string{"/hum/README.md"}}, &d)
	if d.DraftID == "" || d.Rev != 0 || d.Base.Seq != 1 {
		t.Fatalf("draft = %+v", d)
	}

	var w client.RevisionResult
	call(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/README.md", "content": "hello hum\n"}, &w)
	if w.Rev != 1 || len(w.Changed) != 1 || w.Changed[0].Op != "modify" {
		t.Fatalf("first write = %+v", w)
	}
	call(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/README.md", "content": "hello hum!\n"}, &w)
	if w.Rev != 2 {
		t.Fatalf("second write = %+v", w)
	}
	ws := writes(srv)
	if !strings.Contains(ws[1].Body, `"base_blob":"`+clienttest.Blob("hello\n")+`"`) ||
		!strings.Contains(ws[1].Body, `"expected_rev":0`) {
		t.Errorf("first write did not build on the read: %s", ws[1].Body)
	}
	if !strings.Contains(ws[2].Body, `"base_blob":"`+clienttest.Blob("hello hum\n")+`"`) ||
		!strings.Contains(ws[2].Body, `"expected_rev":1`) {
		t.Errorf("second write did not build on the first: %s", ws[2].Body)
	}

	var m client.MergeResponse
	call(t, cs, "hum_submit", map[string]any{"draft": d.DraftID}, &m)
	if !m.Merged || m.Unchanged || m.Seq != 2 || m.Ref != "main" {
		t.Errorf("merge = %+v", m)
	}
	if !strings.Contains(writes(srv)[3].Body, `"rev":2`) {
		t.Errorf("submit did not send the current rev: %s", writes(srv)[3].Body)
	}
	if got, _ := srv.MainFile("/hum/README.md"); got != "hello hum!\n" {
		t.Errorf("main content = %q", got)
	}
}

// TestNewFileAndOutput: a path the session never saw is added, and the tool
// output is humd's body unchanged (fields the client has no type for too).
func TestNewFileAndOutput(t *testing.T) {
	srv, b := humd(t, nil)
	cs := connect(t, b)
	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "new", "paths": []string{"/hum/docs/"}}, &d)
	res := callRaw(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/docs/a.md", "content": "a\n"})
	if res.IsError {
		t.Fatal(text(res))
	}
	if !strings.Contains(writes(srv)[1].Body, `"op":"add"`) {
		t.Errorf("want op add: %s", writes(srv)[1].Body)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(text(res)), &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["auto_merged"]; !ok || got["base_seq"] != float64(1) {
		t.Errorf("output is not humd's body: %s", text(res))
	}
}

// TestSubmitConflictPassedThrough: main moves after this session read the
// file, so submit fails with humd's 9.7 object, unchanged, next included.
func TestSubmitConflictPassedThrough(t *testing.T) {
	_, b := humd(t, map[string]string{"/hum/a.md": "v1"})
	cs := connect(t, b)

	var f client.FileResponse
	call(t, cs, "hum_read", map[string]any{"path": "/hum/a.md"}, &f)
	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "edit a", "paths": []string{"/hum/"}}, &d)
	var w client.RevisionResult
	call(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/a.md", "content": "mine"}, &w)

	// Someone else merges first.
	ctx := context.Background()
	other, err := b.OpenDraft(ctx, client.OpenDraftRequest{Title: "other", Paths: []string{"/hum/a.md"}}, "other:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.WriteChanges(ctx, other.DraftID, client.ChangesRequest{Changes: []client.Change{
		{Path: "/hum/a.md", Op: "modify", BaseBlob: &f.Blob, ContentB64: client.InlineContent([]byte("theirs"))}}}, "other:2"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Merge(ctx, other.DraftID, 1, "other:3"); err != nil {
		t.Fatal(err)
	}

	e, raw := toolErr(t, cs, "hum_submit", map[string]any{"draft": d.DraftID})
	if e.Code != "MERGE_CONFLICT" || len(e.Next) == 0 || !strings.Contains(e.Next[0], d.DraftID) {
		t.Fatalf("error = %+v, want MERGE_CONFLICT with next naming the draft", e)
	}
	if e.RequestID != "req_test" || e.Details["draft_id"] != d.DraftID {
		t.Errorf("request_id or details lost: %s", raw)
	}
	cs2, ok := e.Details["conflicts"].([]any)
	if !ok || len(cs2) != 1 {
		t.Errorf("details.conflicts = %v", e.Details["conflicts"])
	}
	if !strings.Contains(raw, `"retryable":false`) {
		t.Errorf("object not passed through as sent: %s", raw)
	}
}

func TestWriteOutOfScope(t *testing.T) {
	_, b := humd(t, nil)
	cs := connect(t, b)
	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "docs only", "paths": []string{"/hum/docs/"}}, &d)
	e, _ := toolErr(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/cmd/main.go", "content": "x"})
	if e.Code != "OUT_OF_DRAFT_SCOPE" || len(e.Next) != 1 || e.Next[0] != "hum draft scope "+d.DraftID+" --add /hum/cmd/main.go" {
		t.Errorf("error = %+v", e)
	}
}

// TestWriteCap: content over 1 MB never reaches humd; exactly 1 MB does.
func TestWriteCap(t *testing.T) {
	srv, b := humd(t, nil)
	cs := connect(t, b)
	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "big", "paths": []string{"/hum/"}}, &d)
	before := len(srv.Requests())

	big := strings.Repeat("x", client.InlineContentLimit+1)
	e, _ := toolErr(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/big.txt", "content": big})
	if e.Code != "TOO_LARGE" || e.Details["limit"] != float64(client.InlineContentLimit) ||
		e.Details["actual"] != float64(len(big)) || len(e.Next) != 1 || !strings.HasPrefix(e.Next[0], "hum write /hum/big.txt") {
		t.Errorf("error = %+v", e)
	}
	if n := len(srv.Requests()); n != before {
		t.Errorf("an oversized write reached humd (%d requests)", n-before)
	}

	var w client.RevisionResult
	call(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/big.txt", "content": big[1:]}, &w)
	if w.Rev != 1 {
		t.Errorf("1 MB write = %+v", w)
	}
}

// TestIdempotencyKeys: every write tool call sends "<process>:<n>", reads
// send none, and a retried request inside one call keeps the call's key.
func TestIdempotencyKeys(t *testing.T) {
	srv, b := humd(t, map[string]string{"/hum/a.md": "a"})
	cs := connect(t, b)
	var f client.FileResponse
	call(t, cs, "hum_read", map[string]any{"path": "/hum/a.md"}, &f)
	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "a", "paths": []string{"/hum/a.md"}}, &d)
	srv.Fail("POST /drafts/"+d.DraftID+"/changes", clienttest.Failure{Status: 503, Code: "UNAVAILABLE"})
	var w client.RevisionResult
	call(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/a.md", "content": "b"}, &w)
	var m client.MergeResponse
	call(t, cs, "hum_submit", map[string]any{"draft": d.DraftID}, &m)

	var keys []string
	for _, r := range srv.Requests() {
		if r.Method == "GET" && r.IdempotencyKey != "" {
			t.Errorf("read %s sent key %q", r.Path, r.IdempotencyKey)
		}
		if r.Method == "POST" {
			keys = append(keys, r.IdempotencyKey)
		}
	}
	want := []string{"test:1", "test:2", "test:2", "test:3"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Errorf("keys = %v, want %v", keys, want)
	}
}

// TestUnreachable: a client-side failure still comes back as a 9.7 object.
func TestUnreachable(t *testing.T) {
	c := client.New("http://127.0.0.1:1", clienttest.Key)
	c.MaxRetries = -1
	cs := connect(t, NewHTTP(c))
	e, _ := toolErr(t, cs, "hum_read", map[string]any{"path": "/hum/a.md"})
	if e.Code != "UNAVAILABLE" || len(e.Next) == 0 || e.Details == nil {
		t.Errorf("error = %+v", e)
	}
}

// TestFake: the backend of "hum mcp --fake" runs the same loop.
func TestFake(t *testing.T) {
	fake := NewFake(map[string]string{"/hum/README.md": "hi\n"})
	defer fake.Close()
	cs := connect(t, fake)
	var f client.FileResponse
	call(t, cs, "hum_read", map[string]any{"path": "/hum/README.md"}, &f)
	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "t", "paths": []string{"/hum/"}}, &d)
	var w client.RevisionResult
	call(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/README.md", "content": "hi hum\n"}, &w)
	var m client.MergeResponse
	call(t, cs, "hum_submit", map[string]any{"draft": d.DraftID}, &m)
	if got, _ := fake.Main("/hum/README.md"); got != "hi hum\n" {
		t.Errorf("main = %q", got)
	}
}

// TestReadManyListDeleteStatus: hum_read_many remembers blobs like hum_read,
// so hum_delete needs no base_blob; hum_list adds the trailing slash;
// hum_draft_status shows the draft, its diff and its conflicts.
func TestReadManyListDeleteStatus(t *testing.T) {
	srv, b := humd(t, map[string]string{"/hum/a.md": "a", "/hum/docs/b.md": "b"})
	cs := connect(t, b)

	var many client.BatchGetResponse
	call(t, cs, "hum_read_many", map[string]any{"paths": []string{"/hum/a.md", "/hum/docs/b.md", "/hum/none.md"}}, &many)
	if len(many.Files) != 3 || !many.Files[1].Exists || many.Files[2].Exists {
		t.Fatalf("read_many = %+v", many.Files)
	}

	var tree client.TreeResponse
	call(t, cs, "hum_list", map[string]any{"path": "/hum"}, &tree)
	if tree.Path != "/hum/" || len(tree.Entries) != 2 || tree.Entries[0].Name != "a.md" || tree.Entries[1].Type != "dir" {
		t.Fatalf("list = %+v", tree)
	}

	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "tidy", "paths": []string{"/hum/"}}, &d)
	var w client.RevisionResult
	call(t, cs, "hum_delete", map[string]any{"draft": d.DraftID, "path": "/hum/docs/b.md"}, &w)
	if w.Rev != 1 || w.Changed[0].Op != "delete" {
		t.Fatalf("delete = %+v", w)
	}
	if body := writes(srv)[1].Body; !strings.Contains(body, `"base_blob":"`+clienttest.Blob("b")+`"`) {
		t.Errorf("delete did not use the blob read by hum_read_many: %s", body)
	}

	var st struct {
		Draft     client.Draft           `json:"draft"`
		Diff      client.DiffResponse    `json:"diff"`
		Conflicts client.ConflictDetails `json:"conflicts"`
	}
	call(t, cs, "hum_draft_status", map[string]any{"draft": d.DraftID}, &st)
	if st.Draft.DraftID != d.DraftID || st.Draft.Rev != 1 || len(st.Diff.Entries) != 1 ||
		st.Diff.Entries[0].Op != "delete" || st.Conflicts.Conflicts == nil || len(st.Conflicts.Conflicts) != 0 {
		t.Fatalf("status = %+v", st)
	}

	var ab client.Draft
	call(t, cs, "hum_abandon", map[string]any{"draft": d.DraftID, "reason": "not needed"}, &ab)
	if ab.State != "abandoned" {
		t.Fatalf("abandon = %+v", ab)
	}
	e, _ := toolErr(t, cs, "hum_submit", map[string]any{"draft": d.DraftID})
	if e.Code != "DRAFT_CLOSED" {
		t.Errorf("submit after abandon = %+v", e)
	}
	if last := writes(srv); last[2].IdempotencyKey != "test:3" || !strings.Contains(last[2].Body, "not needed") {
		t.Errorf("abandon request = %+v", last[2])
	}
}

// TestDeleteUnseen: deleting a file the session never saw sends no
// base_blob, and humd's refusal comes back with its next commands.
func TestDeleteUnseen(t *testing.T) {
	_, b := humd(t, map[string]string{"/hum/a.md": "a"})
	cs := connect(t, b)
	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "rm", "paths": []string{"/hum/"}}, &d)
	e, _ := toolErr(t, cs, "hum_delete", map[string]any{"draft": d.DraftID, "path": "/hum/a.md"})
	if e.Code != "BASE_MISMATCH" || len(e.Next) == 0 || !strings.Contains(e.Next[0], "hum cat /hum/a.md") {
		t.Errorf("error = %+v", e)
	}
}

// TestHistoryAndConflictLoop walks the rest of 9.9: hints from hum_active,
// hum_log, hum_show and hum_diff after someone else merges, then hum_sync
// into a conflict, hum_resolve it, write on top and submit.
func TestHistoryAndConflictLoop(t *testing.T) {
	srv, b := humd(t, map[string]string{"/hum/a.md": "one\n"})
	cs := connect(t, b)
	ctx := context.Background()

	var f client.FileResponse
	call(t, cs, "hum_read", map[string]any{"path": "/hum/a.md"}, &f)
	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "mine", "paths": []string{"/hum/"}}, &d)
	var w client.RevisionResult
	call(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/a.md", "content": "mine\n"}, &w)

	other, _ := b.OpenDraft(ctx, client.OpenDraftRequest{Title: "theirs", Paths: []string{"/hum/a.md"}}, "o:1")
	var act client.ActiveChangesResponse
	call(t, cs, "hum_active", map[string]any{"paths": []string{"/hum/a.md"}}, &act)
	if len(act.Items) != 2 || act.Items[0].How != "modified" || act.Items[1].How != "declared" {
		t.Fatalf("active = %+v", act.Items)
	}
	if _, err := b.WriteChanges(ctx, other.DraftID, client.ChangesRequest{Changes: []client.Change{
		{Path: "/hum/a.md", Op: "modify", BaseBlob: &f.Blob, ContentB64: client.InlineContent([]byte("theirs\n"))}}}, "o:2"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Merge(ctx, other.DraftID, 1, "o:3"); err != nil {
		t.Fatal(err)
	}

	var h client.HistoryResponse
	call(t, cs, "hum_log", map[string]any{"path": "/hum/a.md", "limit": 5}, &h)
	if len(h.Entries) != 2 || h.Entries[0].Seq != 2 || h.Entries[0].Message != "theirs" {
		t.Fatalf("log = %+v", h.Entries)
	}
	for _, name := range []string{"main@2", "2"} {
		var c client.Changeset
		call(t, cs, "hum_show", map[string]any{"changeset": name}, &c)
		if c.Seq != 2 || len(c.Files) != 1 || c.Files[0].Path != "/hum/a.md" {
			t.Fatalf("show %s = %+v", name, c)
		}
	}
	if e, _ := toolErr(t, cs, "hum_show", map[string]any{"changeset": "main@x"}); e.Code != "INVALID_ARGUMENT" || len(e.Next) == 0 {
		t.Errorf("bad changeset = %+v", e)
	}
	var df client.DiffResponse
	call(t, cs, "hum_diff", map[string]any{"from": "main@1", "to": "main@2", "prefix": "/hum/"}, &df)
	if len(df.Entries) != 1 || df.Entries[0].Op != "modify" {
		t.Fatalf("diff = %+v", df)
	}

	e, _ := toolErr(t, cs, "hum_sync", map[string]any{"draft": d.DraftID})
	if e.Code != "MERGE_CONFLICT" || len(e.Next) != 3 || e.Next[1] != "hum sync "+d.DraftID {
		t.Fatalf("sync = %+v", e)
	}
	var st struct {
		Draft     client.Draft           `json:"draft"`
		Conflicts client.ConflictDetails `json:"conflicts"`
	}
	call(t, cs, "hum_draft_status", map[string]any{"draft": d.DraftID}, &st)
	if st.Draft.State != "conflicted" || st.Draft.Conflicts != 1 || len(st.Conflicts.Conflicts) != 1 ||
		st.Conflicts.Conflicts[0].Path != "/hum/a.md" {
		t.Fatalf("status = %+v", st)
	}
	if e, _ := toolErr(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/a.md", "content": "x"}); e.Code != "CONFLICT_UNRESOLVED" {
		t.Errorf("write on a conflict = %+v", e)
	}
	before := len(srv.Requests())
	if e, _ := toolErr(t, cs, "hum_resolve", map[string]any{"draft": d.DraftID, "path": "/hum/a.md", "take": "content"}); e.Code != "INVALID_ARGUMENT" {
		t.Errorf("resolve without content = %+v", e)
	}
	if len(srv.Requests()) != before {
		t.Error("resolve without content reached humd")
	}

	call(t, cs, "hum_resolve", map[string]any{"draft": d.DraftID, "path": "/hum/a.md", "take": "content", "content": "both\n"}, &w)
	if w.State != "open" || w.Rev != 3 {
		t.Fatalf("resolve = %+v", w)
	}
	call(t, cs, "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/a.md", "content": "both!\n"}, &w)
	var m client.MergeResponse
	call(t, cs, "hum_submit", map[string]any{"draft": d.DraftID}, &m)
	if got, _ := srv.MainFile("/hum/a.md"); got != "both!\n" || m.Seq != 3 {
		t.Errorf("main = %q at %d", got, m.Seq)
	}

	var keys []string
	for _, r := range writes(srv) {
		keys = append(keys, r.IdempotencyKey)
	}
	want := "test:1,test:2,o:1,o:2,o:3,test:3,test:4,test:5,test:6,test:7"
	if strings.Join(keys, ",") != want {
		t.Errorf("keys = %v, want %s", keys, want)
	}
}

func TestParseChangeset(t *testing.T) {
	for in, want := range map[string]struct {
		ref string
		seq int64
		ok  bool
	}{
		"main@1237": {"main", 1237, true}, "legacy/hum@12": {"legacy/hum", 12, true}, "7": {"", 7, true},
		"@3": {"", 0, false}, "main@0": {"main", 0, false}, "main": {"", 0, false},
	} {
		ref, seq, ok := parseChangeset(in)
		if ok != want.ok || (ok && (ref != want.ref || seq != want.seq)) {
			t.Errorf("parseChangeset(%q) = %q, %d, %v", in, ref, seq, ok)
		}
	}
}

// TestIdempotencyKeysPerProcessStart: the default prefix carries a ULID taken
// when the server starts, so two servers in the same process (the same pid,
// as after a restart in a container) never send humd the same key.
func TestIdempotencyKeysPerProcessStart(t *testing.T) {
	keyRE := regexp.MustCompile(`^mcp-[0-9]+-[0-9A-HJKMNP-TV-Z]{26}:1$`)
	srv, b := humd(t, nil)
	for i := 0; i < 50; i++ {
		cs := connectWith(t, b, nil)
		var d client.DraftOpened
		call(t, cs, "hum_draft_open", map[string]any{"title": "a", "paths": []string{"/hum/a.md"}}, &d)
	}
	seen := map[string]bool{}
	for _, r := range writes(srv) {
		k := r.IdempotencyKey
		if !keyRE.MatchString(k) {
			t.Fatalf("key %q does not look like mcp-<pid>-<ULID>:1", k)
		}
		if !strings.HasPrefix(k, fmt.Sprintf("mcp-%d-", os.Getpid())) {
			t.Errorf("key %q does not start with this pid", k)
		}
		if len(k) > 200 {
			t.Errorf("key %q is longer than the 200 characters humd takes", k)
		}
		if seen[k] {
			t.Fatalf("a later server reused key %q", k)
		}
		seen[k] = true
	}
	if len(seen) != 50 {
		t.Errorf("humd saw %d keys, want 50", len(seen))
	}
}
