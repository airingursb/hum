package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// failing is a Backend whose every call fails with NOT_FOUND.
type failing struct{}

var errGone = &Error{Code: "NOT_FOUND", Message: "gone", Next: []string{"hum ls /hum/"}, Details: map[string]any{}}

func (failing) ReadFile(context.Context, client.ReadFileRequest) (*client.FileResponse, error) {
	return nil, errGone
}
func (failing) BatchGetFiles(context.Context, client.BatchGetRequest) (*client.BatchGetResponse, error) {
	return nil, errGone
}
func (failing) Tree(context.Context, client.TreeRequest) (*client.TreeResponse, error) {
	return nil, errGone
}
func (failing) History(context.Context, client.HistoryRequest) (*client.HistoryResponse, error) {
	return nil, errGone
}
func (failing) Diff(context.Context, client.DiffRequest) (*client.DiffResponse, error) {
	return nil, errGone
}
func (failing) Changeset(context.Context, int64, string) (*client.Changeset, error) {
	return nil, errGone
}
func (failing) ActiveChanges(context.Context, []string, string) (*client.ActiveChangesResponse, error) {
	return nil, errGone
}
func (failing) OpenDraft(context.Context, client.OpenDraftRequest, string) (*client.DraftOpened, error) {
	return nil, errGone
}
func (failing) GetDraft(context.Context, string) (*client.Draft, error) {
	return nil, errGone
}
func (failing) DraftDiff(context.Context, string, client.DraftDiffRequest) (*client.DiffResponse, error) {
	return nil, errGone
}
func (failing) DraftConflicts(context.Context, string) (*client.ConflictDetails, error) {
	return nil, errGone
}
func (failing) WriteChanges(context.Context, string, client.ChangesRequest, string) (*client.RevisionResult, error) {
	return nil, errGone
}
func (failing) Rebase(context.Context, string, client.RebaseRequest, string) (*client.RevisionResult, error) {
	return nil, errGone
}
func (failing) Resolve(context.Context, string, client.ResolveRequest, string) (*client.RevisionResult, error) {
	return nil, errGone
}
func (failing) Merge(context.Context, string, int, string) (*client.MergeResponse, error) {
	return nil, errGone
}
func (failing) Abandon(context.Context, string, string, string) (*client.Draft, error) {
	return nil, errGone
}

// TestErrorsCarryErrorObject: a failed tool call carries the 9.7 object in
// its text and the same object as structuredContent, for every tool, never
// a zero-value success. The SDK writes any non-nil output into
// structuredContent, so a handler that returned a zero value with its error
// would show a client that prefers structuredContent an empty result.
func TestErrorsCarryErrorObject(t *testing.T) {
	args := map[string]map[string]any{
		"hum_read":         {"path": "/hum/missing.md"},
		"hum_read_many":    {"paths": []string{"/hum/a.md"}},
		"hum_list":         {"path": "/hum/"},
		"hum_log":          {"path": "/hum/a.md"},
		"hum_diff":         {"from": "main@1", "to": "main@2", "prefix": "/hum/"},
		"hum_show":         {"changeset": "main@2"},
		"hum_active":       {"paths": []string{"/hum/"}},
		"hum_draft_open":   {"title": "t", "paths": []string{"/hum/"}},
		"hum_draft_status": {"draft": "d1"},
		"hum_write":        {"draft": "d1", "path": "/hum/a.md", "content": "x"},
		"hum_delete":       {"draft": "d1", "path": "/hum/a.md"},
		"hum_submit":       {"draft": "d1"},
		"hum_sync":         {"draft": "d1"},
		"hum_resolve":      {"draft": "d1", "path": "/hum/a.md", "take": "draft"},
		"hum_abandon":      {"draft": "d1"},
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

	// Errors made up before the backend is called.
	big := strings.Repeat("x", client.InlineContentLimit+1)
	local := []struct {
		tool string
		args map[string]any
		code string
	}{
		{"hum_show", map[string]any{"changeset": "not a changeset"}, "INVALID_ARGUMENT"},
		{"hum_write", map[string]any{"draft": "d1", "path": "/hum/big", "content": big}, "TOO_LARGE"},
		{"hum_resolve", map[string]any{"draft": "d1", "path": "/hum/a.md", "take": "content"}, "INVALID_ARGUMENT"},
		{"hum_resolve", map[string]any{"draft": "d1", "path": "/hum/a.md", "take": "content", "content": big}, "TOO_LARGE"},
	}
	for _, l := range local {
		res := callRaw(t, cs, l.tool, l.args)
		if !res.IsError {
			t.Errorf("%s local error: IsError = false", l.tool)
		}
		checkErrorResult(t, l.tool, res, l.code)
	}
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
