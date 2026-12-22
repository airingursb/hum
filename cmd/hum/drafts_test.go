package main

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func openDraft(t *testing.T, srv *clienttest.Server, paths string) string {
	t.Helper()
	r := run(t, srv, nil, "", "draft", "new", "work", "--paths", paths)
	if r.code != 0 {
		t.Fatalf("draft new: exit %d: %s", r.code, r.stdout)
	}
	return r.out(t)["draft_id"].(string)
}

func TestShow(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n"})
	defer srv.Close()
	mergeOne(t, srv, "/hum/a.md", "a2\n")

	r := run(t, srv, nil, "", "show", "main@2")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	m := r.out(t)
	files := m["files"].([]any)
	if m["seq"] != 2.0 || m["kind"] != "normal" || m["draft_rev"] != 1.0 || len(files) != 1 ||
		files[0].(map[string]any)["path"] != "/hum/a.md" || files[0].(map[string]any)["merge_kind"] != "as_is" {
		t.Fatalf("unexpected changeset: %s", r.stdout)
	}
	if req := srv.Requests()[len(srv.Requests())-1]; req.Path != "/changesets/2" || req.Query != "" {
		t.Fatalf("request: %+v", req)
	}

	r = run(t, srv, nil, "", "show", "-H", "2")
	if r.code != 0 || !strings.Contains(r.stdout, "changeset main@2") || !strings.Contains(r.stdout, "modify  as_is  /hum/a.md") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "show", "legacy/hum@1")
	if q := srv.Requests()[len(srv.Requests())-1].Query; q != "ref=legacy%2Fhum" || r.code != apierr.ExitNotFound {
		t.Fatalf("legacy: query %q, exit %d: %s", q, r.code, r.stdout)
	}
	for _, bad := range []string{"main@x", "main@0", "draft/d_1@r1"} {
		if r = run(t, srv, nil, "", "show", bad); r.code != apierr.ExitUsage {
			t.Errorf("show %s: exit %d: %s", bad, r.code, r.stdout)
		}
	}
	if r = run(t, srv, nil, "", "show", "main@9"); r.code != apierr.ExitNotFound {
		t.Errorf("missing: exit %d", r.code)
	}
}

func TestShowPatch(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/docs/a.md": "a\n"})
	defer srv.Close()
	mergeOne(t, srv, "/hum/docs/a.md", "a2\n")

	r := run(t, srv, nil, "", "show", "main@2", "--patch")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	m := r.out(t)
	d, _ := m["diff"].(map[string]any)
	es, _ := d["entries"].([]any)
	want := "--- a/hum/docs/a.md\n+++ b/hum/docs/a.md\n@@ -1,1 +1,1 @@\n-a\n+a2\n"
	if m["seq"] != 2.0 || d["from"] != "main@1" || d["to"] != "main@2" || len(es) != 1 || es[0].(map[string]any)["unified"] != want {
		t.Fatalf("--patch: %s", r.stdout)
	}
	if req := srv.Requests()[len(srv.Requests())-1]; req.Path != "/diff" ||
		req.Query != "format=unified&from=main%401&prefix=%2Fhum%2Fdocs%2F&to=main%402" {
		t.Fatalf("diff request: %+v", req)
	}

	r = run(t, srv, nil, "", "show", "-H", "2", "--patch")
	if r.code != 0 || !strings.Contains(r.stdout, "modify  as_is  /hum/docs/a.md\n\nmain@1..main@2 under /hum/docs/: 1 paths\nmodify /hum/docs/a.md\n"+want) {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}

	// main@1 is the import: its parent is main@0, before any file.
	r = run(t, srv, nil, "", "show", "main@1", "--patch")
	d, _ = r.out(t)["diff"].(map[string]any)
	if es, _ = d["entries"].([]any); r.code != 0 || len(es) != 1 || es[0].(map[string]any)["op"] != "add" ||
		!strings.HasPrefix(es[0].(map[string]any)["unified"].(string), "--- /dev/null\n") {
		t.Fatalf("first changeset: exit %d: %s", r.code, r.stdout)
	}

	// Without --patch there is no diff request and no "diff" member.
	n := len(srv.Requests())
	if r = run(t, srv, nil, "", "show", "main@2"); r.out(t)["diff"] != nil || len(srv.Requests()) != n+1 {
		t.Fatalf("plain show: %s", r.stdout)
	}
}

func TestCommonDir(t *testing.T) {
	for _, tc := range []struct {
		paths []string
		want  string
	}{
		{nil, "/"},
		{[]string{"/hum/a.md"}, "/hum/"},
		{[]string{"/hum/internal/merge/a.go", "/hum/internal/mergex/b.go"}, "/hum/internal/"},
		{[]string{"/hum/a/b.go", "/hum/a/c/d.go"}, "/hum/a/"},
		{[]string{"/hum/a.md", "/kb/b.md"}, "/"},
	} {
		if got := commonDir(tc.paths); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.paths, got, tc.want)
		}
	}
}

func TestConflicts(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "base\n"})
	defer srv.Close()
	id := conflicted(t, srv)

	r := run(t, srv, nil, "", "conflicts", id)
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	cs := r.out(t)["conflicts"].([]any)
	if len(cs) != 1 || cs[0].(map[string]any)["path"] != "/hum/a.md" || r.out(t)["against"] != "main@2" {
		t.Fatalf("unexpected conflicts: %s", r.stdout)
	}
	r = run(t, srv, env{"HUM_DRAFT": id}, "", "conflicts", "-H")
	for _, want := range []string{"/hum/a.md  (both_modified, text)", "changed on target by user:other in main@2",
		"next: hum resolve " + id + " /hum/a.md --take target", "--take file --from <file>"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("-H lacks %q:\n%s", want, r.stdout)
		}
	}
	if r = run(t, srv, nil, "", "resolve", id, "/hum/a.md", "--take", "draft"); r.code != 0 {
		t.Fatalf("resolve: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "conflicts", id, "-H")
	if !strings.Contains(r.stdout, "has no conflicts") || !strings.Contains(r.stdout, "next: hum submit "+id) {
		t.Fatalf("after resolve: %s", r.stdout)
	}
	if r = run(t, srv, nil, "", "conflicts", "d_none"); r.code != apierr.ExitNotFound {
		t.Fatalf("unknown draft: exit %d", r.code)
	}
}

func TestDraftListScopeRestore(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n"})
	defer srv.Close()
	id := openDraft(t, srv, "/hum/a.md")
	other := openDraft(t, srv, "/hum/docs/")

	r := run(t, srv, nil, "", "draft", "list", "--prefix", "/hum/docs/")
	ds := r.out(t)["drafts"].([]any)
	if r.code != 0 || len(ds) != 1 || ds[0].(map[string]any)["draft_id"] != other {
		t.Fatalf("list --prefix: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "draft", "list", "--jsonl")
	if lines := strings.Split(strings.TrimSpace(r.stdout), "\n"); r.code != 0 || len(lines) != 2 || !strings.Contains(lines[0], other) {
		t.Fatalf("--jsonl: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "draft", "list", "-H")
	if !strings.Contains(r.stdout, "DRAFT") || !strings.Contains(r.stdout, id) {
		t.Fatalf("-H: %s", r.stdout)
	}

	r = run(t, srv, nil, "", "draft", "scope", id, "--add", "/hum/b.md,/hum/c.md")
	if r.code != 0 || len(r.out(t)["paths"].([]any)) != 3 {
		t.Fatalf("scope add: exit %d: %s", r.code, r.stdout)
	}
	if req := srv.Requests()[len(srv.Requests())-1]; req.IdempotencyKey == "" || !strings.Contains(req.Body, `"expected_rev":0`) {
		t.Fatalf("scope request: %+v", req)
	}
	r = run(t, srv, nil, "", "draft", "scope", id, "--remove", "/hum/c.md", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "now covers /hum/a.md /hum/b.md") {
		t.Fatalf("scope remove: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "draft", "scope", id); r.code != apierr.ExitUsage {
		t.Fatalf("no --add/--remove: exit %d", r.code)
	}
	if r = run(t, srv, nil, "", "draft", "scope", id, "--add", "/etc/x"); r.code != apierr.ExitAuth {
		t.Fatalf("forbidden path: exit %d: %s", r.code, r.stdout)
	}

	if r = run(t, srv, nil, "", "draft", "restore", id); r.code != apierr.ExitNotFound || r.errCode(t) != "DRAFT_CLOSED" {
		t.Fatalf("restore open draft: exit %d: %s", r.code, r.stdout)
	}
	run(t, srv, nil, "", "abandon", id)
	r = run(t, srv, nil, "", "draft", "list", "--state", "abandoned")
	if ds := r.out(t)["drafts"].([]any); len(ds) != 1 || ds[0].(map[string]any)["restore_until"] == nil {
		t.Fatalf("list abandoned: %s", r.stdout)
	}
	r = run(t, srv, nil, "", "draft", "restore", id, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "restored "+id+": open") {
		t.Fatalf("restore: exit %d: %s", r.code, r.stdout)
	}
}

func TestDiffDraft(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n"})
	defer srv.Close()
	id := openDraft(t, srv, "/hum/")
	run(t, srv, nil, "b\n", "write", "/hum/b.md", "--draft", id)

	r := run(t, srv, nil, "", "diff", id)
	es := r.out(t)["entries"].([]any)
	if r.code != 0 || len(es) != 1 || es[0].(map[string]any)["op"] != "add" || es[0].(map[string]any)["new_mode"] != "file" {
		t.Fatalf("diff draft: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "diff", "draft/"+id, "--rev", "1", "--against", "base", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "add    /hum/b.md") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
	if q := srv.Requests()[len(srv.Requests())-1].Query; q != "against=base&rev=1" {
		t.Fatalf("query %q", q)
	}
	r = run(t, srv, nil, "", "diff", id, "--patch")
	es = r.out(t)["entries"].([]any)
	if want := "--- /dev/null\n+++ b/hum/b.md\n@@ -0,0 +1,1 @@\n+b\n"; r.code != 0 || len(es) != 1 || es[0].(map[string]any)["unified"] != want {
		t.Fatalf("--patch: exit %d: %s", r.code, r.stdout)
	}
	if q := srv.Requests()[len(srv.Requests())-1].Query; q != "format=unified" {
		t.Fatalf("--patch query %q", q)
	}
	r = run(t, srv, nil, "", "diff", id, "--patch", "--rev", "1", "-H")
	if want := "add    /hum/b.md\n--- /dev/null\n+++ b/hum/b.md\n@@ -0,0 +1,1 @@\n+b\n"; r.code != 0 || !strings.HasSuffix(r.stdout, want) {
		t.Fatalf("--patch -H: exit %d: %q", r.code, r.stdout)
	}
	if q := srv.Requests()[len(srv.Requests())-1].Query; q != "format=unified&rev=1" {
		t.Fatalf("--patch --rev query %q", q)
	}
	for _, args := range [][]string{{"diff", "main@1"}, {"diff", "main@1", "main@1", "/hum/", "--rev", "1"}} {
		if r = run(t, srv, nil, "", args...); r.code != apierr.ExitUsage {
			t.Errorf("%v: exit %d: %s", args, r.code, r.stdout)
		}
	}
}

func TestMv(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "hello\n"})
	defer srv.Close()
	id := openDraft(t, srv, "/hum/")

	r := run(t, srv, nil, "", "mv", id, "/hum/a.md", "/hum/b.md", "-m", "rename")
	if r.code != 0 || r.out(t)["rev"] != 1.0 {
		t.Fatalf("mv: exit %d: %s", r.code, r.stdout)
	}
	body := srv.Requests()[len(srv.Requests())-1].Body
	for _, want := range []string{`{"path":"/hum/a.md","op":"delete","base_blob":"` + clienttest.Blob("hello\n") + `"}`,
		`"copy_from":{"path":"/hum/a.md","version":"draft/` + id + `@r0"}`} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %s: %s", want, body)
		}
	}
	if r = run(t, srv, nil, "", "cat", "-H", "/hum/b.md", "--ref", "draft/"+id); r.stdout != "hello\n" {
		t.Fatalf("moved content: %q", r.stdout)
	}
	if r = run(t, srv, nil, "", "cat", "/hum/a.md", "--ref", "draft/"+id); r.code != apierr.ExitNotFound {
		t.Fatalf("old path still there: %s", r.stdout)
	}
	run(t, srv, nil, "", "submit", id)
	if c, ok := srv.MainFile("/hum/b.md"); !ok || c != "hello\n" {
		t.Fatalf("main after submit: %q %v", c, ok)
	}

	id = openDraft(t, srv, "/hum/")
	if r = run(t, srv, env{"HUM_DRAFT": id}, "", "mv", "/hum/none.md", "/hum/x.md"); r.code != apierr.ExitNotFound {
		t.Fatalf("missing source: exit %d: %s", r.code, r.stdout)
	}
	wantMissingHint(t, r, "/hum/none.md does not exist in "+id, "hum ls /hum/ --ref draft/"+id)
	for _, args := range [][]string{{"mv", id, "/hum/b.md"}, {"mv", id, "/hum/b.md", "/hum/b.md"}, {"mv", id, "/hum/", "/hum2/"}} {
		if r = run(t, srv, nil, "", args...); r.code != apierr.ExitUsage {
			t.Errorf("%v: exit %d", args, r.code)
		}
	}
}
