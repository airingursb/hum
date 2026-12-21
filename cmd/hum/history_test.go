package main

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// mergeOne changes path to content through a draft and merges it, so main
// moves to the next seq.
func mergeOne(t *testing.T, srv *clienttest.Server, path, content string) {
	t.Helper()
	r := run(t, srv, nil, "", "draft", "new", "change "+path, "--paths", path)
	if r.code != 0 {
		t.Fatalf("draft new: exit %d: %s", r.code, r.stdout)
	}
	id := r.out(t)["draft_id"].(string)
	if r = run(t, srv, nil, content, "write", path, "--draft", id, "-m", "edit "+path); r.code != 0 {
		t.Fatalf("write: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "submit", id); r.code != 0 {
		t.Fatalf("submit: exit %d: %s", r.code, r.stdout)
	}
}

func TestRefs(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	mergeOne(t, srv, "/hum/a.md", "b")

	r := run(t, srv, nil, "", "refs")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	refs := r.out(t)["refs"].([]any)
	if len(refs) != 1 || refs[0].(map[string]any)["head_seq"] != float64(2) {
		t.Fatalf("unexpected refs: %s", r.stdout)
	}
	r = run(t, srv, nil, "", "refs", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "main@2") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
}

func TestLog(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	mergeOne(t, srv, "/hum/a.md", "b")
	mergeOne(t, srv, "/hum/a.md", "c")

	r := run(t, srv, nil, "", "log", "/hum/a.md", "--limit", "5")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	entries := r.out(t)["entries"].([]any)
	if len(entries) != 3 || entries[0].(map[string]any)["seq"] != float64(3) {
		t.Fatalf("unexpected history: %s", r.stdout)
	}
	if q := srv.Requests()[len(srv.Requests())-1].Query; !strings.Contains(q, "limit=5") || !strings.Contains(q, "path=%2Fhum%2Fa.md") {
		t.Fatalf("query %q", q)
	}

	r = run(t, srv, nil, "", "log", "/hum/a.md", "--jsonl")
	if lines := strings.Split(strings.TrimSpace(r.stdout), "\n"); r.code != 0 || len(lines) != 3 {
		t.Fatalf("jsonl: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "log", "-H", "/hum/a.md")
	if r.code != 0 || !strings.Contains(r.stdout, "main@3") || !strings.Contains(r.stdout, "change /hum/a.md") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "log", "/hum/none.md")
	if r.code != apierr.ExitNotFound || r.errCode(t) != "NOT_FOUND" {
		t.Fatalf("missing: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "log", "a.md")
	if r.code != apierr.ExitUsage {
		t.Fatalf("relative: exit %d: %s", r.code, r.stdout)
	}
}

func TestDiff(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a", "/hum/b.md": "b"})
	defer srv.Close()
	mergeOne(t, srv, "/hum/a.md", "a2")

	r := run(t, srv, nil, "", "diff", "main@1", "main@2", "/hum/")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	entries := r.out(t)["entries"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["path"] != "/hum/a.md" || entries[0].(map[string]any)["op"] != "modify" {
		t.Fatalf("unexpected diff: %s", r.stdout)
	}
	r = run(t, srv, nil, "", "diff", "main@1", "main@2", "/hum/", "--patch", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "modify /hum/a.md\n--- a/hum/a.md\n+++ b/hum/a.md\n") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
	if q := srv.Requests()[len(srv.Requests())-1].Query; !strings.Contains(q, "format=unified") {
		t.Fatalf("query %q", q)
	}

	mergeOne(t, srv, "/hum/bin", "\x00\x01")
	r = run(t, srv, nil, "", "diff", "main@2", "main@3", "/hum/", "--patch", "-H")
	if want := "add    /hum/bin\n  (no line diff: binary or over 1 MB; read it with hum cat /hum/bin --ref main@3)\n"; r.code != 0 ||
		!strings.HasSuffix(r.stdout, want) {
		t.Fatalf("binary -H: exit %d: %q, want suffix %q", r.code, r.stdout, want)
	}
	r = run(t, srv, nil, "", "diff", "main@2", "main@3", "/hum/", "-H")
	if r.code != 0 || strings.Contains(r.stdout, "no line diff") {
		t.Fatalf("note without --patch: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "diff", "main@1", "main@2")
	if r.code != apierr.ExitUsage {
		t.Fatalf("two versions without a prefix: exit %d: %s", r.code, r.stdout)
	}
}

func TestNoLineDiff(t *testing.T) {
	blob, file, exec := "sha256:"+strings.Repeat("1", 64), "file", "exec"
	for _, tc := range []struct {
		e    client.DiffEntry
		want string
	}{
		{client.DiffEntry{Path: "/hum/x", Op: "modify", OldBlob: &blob, NewBlob: &blob, OldMode: &file, NewMode: &exec},
			"mode only: file -> exec"},
		{client.DiffEntry{Path: "/hum/x", Op: "modify", OldBlob: &blob, Pruned: true}, "no line diff: one side's content was reclaimed by the retention policy"},
		{client.DiffEntry{Path: "/hum/x", Op: "delete", OldBlob: &blob},
			"no line diff: binary or over 1 MB; read it with hum cat /hum/x --ref main@1"},
		{client.DiffEntry{Path: "/hum/x", Op: "add", NewBlob: ptr(emptyBlob)}, "empty file, no lines to diff"},
	} {
		if got := noLineDiff(tc.e, "main@1", "main@2"); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.e, got, tc.want)
		}
	}
}

func ptr(s string) *string { return &s }
