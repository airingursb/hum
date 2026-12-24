package api

import (
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// GET /history on a directory and GET /tree?recursive&last_change: the HTTP
// layer passes the parameters to core and renders the new fields.
func TestDirHistoryWire(t *testing.T) {
	h := newHarness(t)
	var got core.HistoryRequest
	h.core.history = func(_ core.Caller, req core.HistoryRequest) (core.HistoryPage, error) {
		got = req
		nb := hashOf(5)
		return core.HistoryPage{Entries: []core.HistoryEntry{{Kind: core.HistoryChange, Ref: "main", Seq: 9, Message: "m",
			By: core.Provenance{Author: "user:alice"}, CreatedAt: t0, FileCount: 3, FilesTruncated: true,
			Files: []core.ChangesetFile{{Path: "/hum/d/a.md", Op: core.OpAdd, NewBlob: &nb, NewMode: core.ModeFile}}}}}, nil
	}
	r := h.do("GET", "/api/v1/history?path=/hum/d/&since=2026-12-22T10:00:00Z&after=main@3&files=true&files_limit=5&limit=7", secretReadOnly, "", nil)
	m := r.json(t)
	if r.status != 200 || got.Path != "/hum/d/" || !got.Since.Equal(time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)) || got.After != "main@3" ||
		!got.Files || got.FilesLimit != 5 || got.Page.Limit != 7 {
		t.Fatalf("history: %d %+v %s", r.status, got, r.body)
	}
	e := m["entries"].([]any)[0].(map[string]any)
	f := e["files"].([]any)[0].(map[string]any)
	if e["file_count"] != float64(3) || e["files_truncated"] != true || f["path"] != "/hum/d/a.md" || f["op"] != "add" || e["op"] != nil {
		t.Fatalf("entry: %s", r.body)
	}
	// directory-only parameters on a file are refused, not ignored
	for _, q := range []string{"since=2026-12-22T10:00:00Z", "after=main@3", "files=true", "files_limit=5"} {
		h.do("GET", "/api/v1/history?path=/hum/a.go&"+q, secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("GET", "/api/v1/history?path=/hum/d/&since=yesterday", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/history?path=/hum/d/&files_limit=1001", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	// a file history has no file_count
	h.core.history = func(_ core.Caller, req core.HistoryRequest) (core.HistoryPage, error) {
		return core.HistoryPage{Entries: []core.HistoryEntry{{Kind: core.HistoryChange, Ref: "main", Seq: 9, Op: core.OpModify, CreatedAt: t0}}}, nil
	}
	if r := h.do("GET", "/api/v1/history?path=/hum/a.go", secretReadOnly, "", nil); r.json(t)["entries"].([]any)[0].(map[string]any)["file_count"] != nil {
		t.Fatalf("file history: %s", r.body)
	}
}

func TestTreeLastChangeWire(t *testing.T) {
	h := newHarness(t)
	var got core.ListTreeRequest
	h.core.listTree = func(_ core.Caller, req core.ListTreeRequest) (core.TreePage, error) {
		got = req
		p := core.TreePage{Version: core.ResolvedVersion{Kind: core.VersionRefHead, Ref: "main", Seq: 12}, Path: req.Path,
			Entries: []core.TreeEntry{{Name: "a/b.md", Type: core.EntryFile, Mode: core.ModeFile, Blob: hashOf(4), Size: 3,
				LastChange: &core.LastChange{Seq: 11, CreatedAt: t0}}}}
		if req.LastChange {
			p.Changes = []core.ChangeInfo{{Seq: 11, Message: "m", By: core.Provenance{Author: "user:alice"}, CreatedAt: t0}}
		}
		return p, nil
	}
	r := h.do("GET", "/api/v1/tree?path=/hum/&recursive=true&last_change=true", secretReadOnly, "", nil)
	m := r.json(t)
	e := m["entries"].([]any)[0].(map[string]any)
	lc, _ := e["last_change"].(map[string]any)
	ch := m["changes"].([]any)
	if r.status != 200 || !got.Recursive || !got.LastChange || lc["seq"] != float64(11) || lc["created_at"] == nil || len(ch) != 1 ||
		ch[0].(map[string]any)["message"] != "m" || ch[0].(map[string]any)["by"].(map[string]any)["author"] != "user:alice" {
		t.Fatalf("tree: %d %+v %s", r.status, got, r.body)
	}
	// without last_change there is no changes field at all
	h.core.listTree = func(_ core.Caller, req core.ListTreeRequest) (core.TreePage, error) {
		return core.TreePage{Version: core.ResolvedVersion{Kind: core.VersionRefHead, Ref: "main", Seq: 12}, Path: req.Path, Entries: []core.TreeEntry{}}, nil
	}
	if m := h.do("GET", "/api/v1/tree?path=/hum/", secretReadOnly, "", nil).json(t); m["changes"] != nil {
		t.Fatalf("changes without asking: %v", m)
	}
	// with last_change and no files, changes is an empty list (present)
	if r := h.do("GET", "/api/v1/tree?path=/hum/&last_change=true", secretReadOnly, "", nil); string(r.body) == "" || r.json(t)["changes"] == nil {
		t.Fatalf("empty changes missing: %s", r.body)
	}
	h.do("GET", "/api/v1/tree?path=/hum/&recursive=maybe", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	// git_sha1: passed to core, rendered as 40 hex on the entries that have it
	id := core.SHA1{0xab, 0x01}
	h.core.listTree = func(_ core.Caller, req core.ListTreeRequest) (core.TreePage, error) {
		got = req
		return core.TreePage{Version: core.ResolvedVersion{Kind: core.VersionRefHead, Ref: "main", Seq: 12}, Path: req.Path,
			Entries: []core.TreeEntry{{Name: "a.md", Type: core.EntryFile, Mode: core.ModeFile, Blob: hashOf(4), Size: 3, GitSHA1: &id},
				{Name: "d", Type: core.EntryDir}}}, nil
	}
	m = h.do("GET", "/api/v1/tree?path=/hum/&git_sha1=true", secretReadOnly, "", nil).json(t)
	es := m["entries"].([]any)
	if !got.GitSHA1 || es[0].(map[string]any)["git_sha1"] != "ab01000000000000000000000000000000000000" || es[1].(map[string]any)["git_sha1"] != nil {
		t.Fatalf("git_sha1: %+v %v", got, m)
	}
	h.do("GET", "/api/v1/tree?path=/hum/&git_sha1=maybe", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
}
