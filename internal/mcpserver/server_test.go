package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestListTools(t *testing.T) {
	cs := connect(t, NewFake(nil))
	res, err := cs.ListTools(context.Background(), nil)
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
	for _, want := range []string{"hum_read", "hum_draft_open", "hum_write", "hum_submit"} {
		if !got[want] {
			t.Errorf("missing tool %s", want)
		}
	}
}

// TestReadDraftSubmit is acceptance item 15 against the fake: read a file,
// open a draft, write without base_blob (the session remembers what it read),
// submit, and see the change on main.
func TestReadDraftSubmit(t *testing.T) {
	fake := NewFake(map[string]string{"/hum/README.md": "hello\n"})
	cs := connect(t, fake)

	var f File
	call(t, cs, "hum_read", map[string]any{"path": "/hum/README.md"}, &f)
	if f.Content != "hello\n" {
		t.Fatalf("read content = %q", f.Content)
	}

	var d Draft
	call(t, cs, "hum_draft_open", map[string]any{"title": "update readme", "paths": []string{"/hum/README.md"}}, &d)
	if d.ID == "" {
		t.Fatal("no draft id")
	}

	var w WriteResult
	call(t, cs, "hum_write", map[string]any{"draft": d.ID, "path": "/hum/README.md", "content": "hello hum\n"}, &w)
	if w.Rev != 2 {
		t.Errorf("rev after write = %d, want 2", w.Rev)
	}

	var s SubmitResult
	call(t, cs, "hum_submit", map[string]any{"draft": d.ID}, &s)
	if s.Changeset != "main@2" {
		t.Errorf("changeset = %q, want main@2", s.Changeset)
	}
	if got, _ := fake.Main("/hum/README.md"); got != "hello hum\n" {
		t.Errorf("main content = %q", got)
	}
}

// TestSubmitConflict: main moves after this session read the file, so the
// submit comes back as a tool error carrying the 9.7 object.
func TestSubmitConflict(t *testing.T) {
	fake := NewFake(map[string]string{"/hum/a.md": "v1"})
	cs := connect(t, fake)

	var f File
	call(t, cs, "hum_read", map[string]any{"path": "/hum/a.md"}, &f)
	var d Draft
	call(t, cs, "hum_draft_open", map[string]any{"title": "edit a", "paths": []string{"/hum/"}}, &d)
	var w WriteResult
	call(t, cs, "hum_write", map[string]any{"draft": d.ID, "path": "/hum/a.md", "content": "mine"}, &w)

	// Someone else merges first.
	ctx := context.Background()
	other, _ := fake.OpenDraft(ctx, OpenDraftRequest{Title: "other", Paths: []string{"/hum/a.md"}})
	if _, err := fake.WriteFile(ctx, WriteRequest{Draft: other.ID, Path: "/hum/a.md", Content: "theirs", BaseBlob: f.Blob}); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.Submit(ctx, SubmitRequest{Draft: other.ID}); err != nil {
		t.Fatal(err)
	}

	res := callRaw(t, cs, "hum_submit", map[string]any{"draft": d.ID})
	if !res.IsError {
		t.Fatal("submit succeeded, want MERGE_CONFLICT")
	}
	var body struct {
		Error Error `json:"error"`
	}
	if err := json.Unmarshal([]byte(text(res)), &body); err != nil {
		t.Fatalf("decode error body %q: %v", text(res), err)
	}
	if body.Error.Code != "MERGE_CONFLICT" || len(body.Error.Next) == 0 {
		t.Errorf("error = %+v, want MERGE_CONFLICT with next", body.Error)
	}
}

func TestWriteOutOfScope(t *testing.T) {
	cs := connect(t, NewFake(nil))
	var d Draft
	call(t, cs, "hum_draft_open", map[string]any{"title": "docs only", "paths": []string{"/hum/docs/"}}, &d)
	res := callRaw(t, cs, "hum_write", map[string]any{"draft": d.ID, "path": "/hum/cmd/main.go", "content": "x"})
	if !res.IsError || !strings.Contains(text(res), "OUT_OF_DRAFT_SCOPE") {
		t.Errorf("want OUT_OF_DRAFT_SCOPE, got %s", text(res))
	}
}

func TestIdempotencyKeys(t *testing.T) {
	rec := &recorder{Backend: NewFake(nil)}
	cs := connect(t, rec)
	var d Draft
	call(t, cs, "hum_draft_open", map[string]any{"title": "a", "paths": []string{"/x"}}, &d)
	var w WriteResult
	call(t, cs, "hum_write", map[string]any{"draft": d.ID, "path": "/x", "content": "1"}, &w)
	want := []string{"test:1", "test:2"}
	if strings.Join(rec.keys, ",") != strings.Join(want, ",") {
		t.Errorf("keys = %v, want %v", rec.keys, want)
	}
}

// TestIdempotencyKeysPerProcessStart: the default prefix carries a ULID taken
// when the server starts, so two servers in the same process (the same pid,
// as after a restart in a container) never hand humd the same key.
func TestIdempotencyKeysPerProcessStart(t *testing.T) {
	keyRE := regexp.MustCompile(`^mcp-[0-9]+-[0-9A-HJKMNP-TV-Z]{26}:1$`)
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		rec := &recorder{Backend: NewFake(nil)}
		cs := connectWith(t, rec, nil)
		var d Draft
		call(t, cs, "hum_draft_open", map[string]any{"title": "a", "paths": []string{"/x"}}, &d)
		if len(rec.keys) != 1 {
			t.Fatalf("keys = %v, want one", rec.keys)
		}
		k := rec.keys[0]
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
			t.Fatalf("server %d reused key %q from an earlier server", i, k)
		}
		seen[k] = true
	}
}

type recorder struct {
	Backend
	keys []string
}

func (r *recorder) OpenDraft(ctx context.Context, req OpenDraftRequest) (Draft, error) {
	r.keys = append(r.keys, req.IdempotencyKey)
	return r.Backend.OpenDraft(ctx, req)
}

func (r *recorder) WriteFile(ctx context.Context, req WriteRequest) (WriteResult, error) {
	r.keys = append(r.keys, req.IdempotencyKey)
	return r.Backend.WriteFile(ctx, req)
}

// failing is a Backend whose every call fails with NOT_FOUND.
type failing struct{}

var errGone = &Error{Code: "NOT_FOUND", Message: "gone", Next: []string{"hum ls /hum/"}, Details: map[string]any{}}

func (failing) ReadFile(context.Context, ReadRequest) (File, error)        { return File{}, errGone }
func (failing) OpenDraft(context.Context, OpenDraftRequest) (Draft, error) { return Draft{}, errGone }
func (failing) WriteFile(context.Context, WriteRequest) (WriteResult, error) {
	return WriteResult{}, errGone
}
func (failing) Submit(context.Context, SubmitRequest) (SubmitResult, error) {
	return SubmitResult{}, errGone
}

// TestErrorsCarryErrorObject: a failed tool call carries the 9.7 object in
// its text and the same object as structuredContent, for every tool. Before,
// the SDK wrote the zero output there, so hum_read on a missing path looked
// like an empty file to a client that prefers structuredContent.
func TestErrorsCarryErrorObject(t *testing.T) {
	args := map[string]map[string]any{
		"hum_read":       {"path": "/hum/missing.md"},
		"hum_draft_open": {"title": "t", "paths": []string{"/hum/"}},
		"hum_write":      {"draft": "d1", "path": "/hum/a.md", "content": "x"},
		"hum_submit":     {"draft": "d1"},
	}
	cs := connect(t, failing{})
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		a, ok := args[tool.Name]
		if !ok {
			t.Errorf("%s: no failing call in this test; add one", tool.Name)
			continue
		}
		res := callRaw(t, cs, tool.Name, a)
		if !res.IsError {
			t.Errorf("%s: IsError = false", tool.Name)
		}
		checkErrorResult(t, tool.Name, res, "NOT_FOUND")
	}

	// The 1 MB cap fails before the backend is called.
	res := callRaw(t, connect(t, NewFake(nil)), "hum_write",
		map[string]any{"draft": "d1", "path": "/hum/big", "content": strings.Repeat("x", maxWrite+1)})
	if !res.IsError {
		t.Error("over-cap write: IsError = false")
	}
	checkErrorResult(t, "hum_write", res, "TOO_LARGE")
}

// checkErrorResult checks that res holds {"error": {...code...}} both as
// text and as structuredContent, and nothing else in structuredContent.
func checkErrorResult(t *testing.T, tool string, res *mcp.CallToolResult, code string) {
	t.Helper()
	var fromText struct {
		Error Error `json:"error"`
	}
	if err := json.Unmarshal([]byte(text(res)), &fromText); err != nil || string(fromText.Error.Code) != code {
		t.Errorf("%s: text %q, want the %s error object", tool, text(res), code)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var sc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &sc); err != nil || len(sc) != 1 || sc["error"] == nil {
		t.Errorf("%s: structuredContent = %s, want only the error object", tool, raw)
		return
	}
	var e Error
	if err := json.Unmarshal(sc["error"], &e); err != nil || string(e.Code) != code {
		t.Errorf("%s: structuredContent error = %s, want code %s", tool, sc["error"], code)
	}
}
