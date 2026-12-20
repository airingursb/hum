package api

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func TestUnifiedDiff(t *testing.T) {
	const eleven = "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\n"
	for _, tc := range []struct {
		name, a, b, want string
	}{
		{"equal", "x\n", "x\n", ""},
		{"two hunks, last line loses its newline", eleven, "a\nB\nc\nd\ne\nf\ng\nh\ni\nJ\nk",
			"--- a/x\n+++ b/x\n" +
				"@@ -1,5 +1,5 @@\n a\n-b\n+B\n c\n d\n e\n" +
				"@@ -7,5 +7,5 @@\n g\n h\n i\n-j\n-k\n+J\n+k\n\\ No newline at end of file\n"},
		{"close changes share one hunk", eleven, "a\nB\nc\nd\ne\nf\nG\nh\ni\nj\nk\n",
			"--- a/x\n+++ b/x\n" +
				"@@ -1,10 +1,10 @@\n a\n-b\n+B\n c\n d\n e\n f\n-g\n+G\n h\n i\n j\n"},
		{"insert into the middle", "a\nb\n", "a\nx\nb\n",
			"--- a/x\n+++ b/x\n@@ -1,2 +1,3 @@\n a\n+x\n b\n"},
		{"add", "", "one\ntwo\n", "--- a/x\n+++ b/x\n@@ -0,0 +1,2 @@\n+one\n+two\n"},
		{"delete", "one\n", "", "--- a/x\n+++ b/x\n@@ -1 +0,0 @@\n-one\n"},
	} {
		if got := unifiedDiff("a/x", "b/x", []byte(tc.a), []byte(tc.b)); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

func TestDiffUnified(t *testing.T) {
	h := newHarness(t)
	oldMod, newMod := hashOf(1), hashOf(2)
	newAdd, oldDel := hashOf(3), hashOf(4)
	bin, big := hashOf(5), hashOf(6)
	entries := []core.DiffEntry{
		{Path: "/hum/a.md", Op: core.OpModify, OldBlob: &oldMod, NewBlob: &newMod, OldMode: core.ModeFile, NewMode: core.ModeFile},
		{Path: "/hum/new.md", Op: core.OpAdd, NewBlob: &newAdd, NewMode: core.ModeFile},
		{Path: "/hum/gone.md", Op: core.OpDelete, OldBlob: &oldDel, OldMode: core.ModeFile},
		{Path: "/hum/run.sh", Op: core.OpChmod, OldBlob: &oldMod, NewBlob: &oldMod, OldMode: core.ModeFile, NewMode: core.ModeExec},
		{Path: "/hum/logo.png", Op: core.OpAdd, NewBlob: &bin, NewMode: core.ModeFile},
		{Path: "/hum/big.txt", Op: core.OpAdd, NewBlob: &big, NewMode: core.ModeFile},
	}
	h.core.draftDiff = func(c core.Caller, req core.DraftDiffRequest) (core.DiffResult, error) {
		return core.DiffResult{From: core.ResolvedVersion{Ref: "main", Seq: 1230}, To: core.ResolvedVersion{DraftID: draftID, DraftRev: 2}, Entries: entries}, nil
	}
	files := map[string]map[string]core.FileResult{
		"main@1230": {
			"/hum/a.md":    {Exists: true, IsText: true, Content: []byte("one\ntwo\n")},
			"/hum/gone.md": {Exists: true, IsText: true, Content: []byte("bye\n")},
			"/hum/a":       {Exists: true, IsText: true, Content: []byte("x\n")},
		},
		"draft/" + draftID + "@r2": {
			"/hum/a.md":     {Exists: true, IsText: true, Content: []byte("one\n2\n")},
			"/hum/new.md":   {Exists: true, IsText: true, Content: []byte("hi\n")},
			"/hum/logo.png": {Exists: true, IsText: false, Content: []byte{0x89, 'P', 'N', 'G', 0}},
			"/hum/big.txt":  {Exists: true, IsText: true, Size: core.InlineContentLimit + 1, DownloadURL: "https://objects.example.com/x"},
		},
	}
	var asked []string
	h.core.readFiles = func(c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		var out core.ReadFilesResult
		for _, f := range req.Files {
			asked = append(asked, req.Version+" "+f.Path)
			r, ok := files[req.Version][f.Path]
			if !ok {
				t.Fatalf("read of %s at %s", f.Path, req.Version)
			}
			r.Path = f.Path
			if r.Size == 0 {
				r.Size = int64(len(r.Content))
			}
			out.Files = append(out.Files, r)
		}
		return out, nil
	}
	r := h.do("GET", "/api/v1/drafts/"+draftID+"/diff?format=unified", secretReadOnly, "", nil)
	m := r.json(t)
	if r.status != 200 {
		t.Fatalf("diff: %d %s", r.status, r.body)
	}
	got := map[string]any{}
	for _, e := range m["entries"].([]any) {
		e := e.(map[string]any)
		got[e["path"].(string)] = e["unified"]
	}
	want := map[string]any{
		"/hum/a.md":     "--- a/hum/a.md\n+++ b/hum/a.md\n@@ -1,2 +1,2 @@\n one\n-two\n+2\n",
		"/hum/new.md":   "--- /dev/null\n+++ b/hum/new.md\n@@ -0,0 +1 @@\n+hi\n",
		"/hum/gone.md":  "--- a/hum/gone.md\n+++ /dev/null\n@@ -1 +0,0 @@\n-bye\n",
		"/hum/run.sh":   nil,
		"/hum/logo.png": nil,
		"/hum/big.txt":  nil,
	}
	for p, w := range want {
		if got[p] != w {
			t.Errorf("%s: unified %q, want %q", p, got[p], w)
		}
	}
	if len(asked) != 6 {
		t.Errorf("reads %v", asked)
	}

	// format=files (the default) reads no content.
	asked = nil
	r = h.do("GET", "/api/v1/drafts/"+draftID+"/diff", secretReadOnly, "", nil)
	if r.status != 200 || len(asked) != 0 {
		t.Fatalf("files: %d %s, reads %v", r.status, r.body, asked)
	}
	for _, e := range r.json(t)["entries"].([]any) {
		if _, ok := e.(map[string]any)["unified"]; ok {
			t.Fatalf("format=files sent unified: %s", r.body)
		}
	}
	// GET /diff renders the same way.
	r = h.do("GET", "/api/v1/diff?from=main@1230&to=draft/d_x@r2&prefix=/hum/&format=unified", secretReadOnly, "", nil)
	if e := r.json(t)["entries"].([]any)[0].(map[string]any); r.status != 200 || e["unified"] != "--- a/hum/a\n+++ /dev/null\n@@ -1 +0,0 @@\n-x\n" {
		t.Fatalf("GET /diff unified: %d %s", r.status, r.body)
	}
	h.do("GET", "/api/v1/drafts/"+draftID+"/diff?format=patch", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
}

// Unified text stops at MaxUnifiedBytes, and a file core calls text but
// that isn't valid UTF-8 gets none (#60).
func TestDiffUnifiedLimits(t *testing.T) {
	h := newHarness(t)
	big := strings.Repeat("x\n", MaxUnifiedBytes/9) // each renders as a bit over a third of the bound
	var entries []core.DiffEntry
	newSide := map[string]core.FileResult{}
	for i, p := range []string{"/hum/1.txt", "/hum/2.txt", "/hum/3.txt", "/hum/4.txt"} {
		b := hashOf(byte(10 + i))
		entries = append(entries, core.DiffEntry{Path: p, Op: core.OpAdd, NewBlob: &b, NewMode: core.ModeFile})
		newSide[p] = core.FileResult{Exists: true, IsText: true, Content: []byte(big)}
	}
	latin1 := hashOf(20)
	entries = append(entries, core.DiffEntry{Path: "/hum/latin1.txt", Op: core.OpAdd, NewBlob: &latin1, NewMode: core.ModeFile})
	newSide["/hum/latin1.txt"] = core.FileResult{Exists: true, IsText: true, Content: []byte("caf\xe9\n")}
	h.core.draftDiff = func(c core.Caller, req core.DraftDiffRequest) (core.DiffResult, error) {
		return core.DiffResult{From: core.ResolvedVersion{Ref: "main", Seq: 1}, To: core.ResolvedVersion{DraftID: draftID, DraftRev: 1}, Entries: entries}, nil
	}
	h.core.readFiles = func(c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		var out core.ReadFilesResult
		for _, f := range req.Files {
			r := newSide[f.Path]
			r.Path, r.Size = f.Path, int64(len(r.Content))
			out.Files = append(out.Files, r)
		}
		return out, nil
	}
	r := h.do("GET", "/api/v1/drafts/"+draftID+"/diff?format=unified", secretReadOnly, "", nil)
	if r.status != 200 {
		t.Fatalf("diff: %d %.300s", r.status, r.body)
	}
	total, with := 0, []string{}
	for _, e := range r.json(t)["entries"].([]any) {
		e := e.(map[string]any)
		if u, ok := e["unified"].(string); ok {
			total += len(u)
			with = append(with, e["path"].(string))
		}
	}
	if total > MaxUnifiedBytes {
		t.Errorf("unified text %d bytes, over %d", total, MaxUnifiedBytes)
	}
	if strings.Join(with, ",") != "/hum/1.txt,/hum/2.txt" {
		t.Errorf("entries with unified text: %v, want the first two only", with)
	}
}
