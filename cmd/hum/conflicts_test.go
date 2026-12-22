package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// conflicted returns a draft whose base is main@1 and which changed
// /hum/a.md, after main moved /hum/a.md on, then syncs it into conflict.
func conflicted(t *testing.T, srv *clienttest.Server) string {
	t.Helper()
	r := run(t, srv, nil, "", "draft", "new", "mine", "--paths", "/hum/")
	id := r.out(t)["draft_id"].(string)
	if r = run(t, srv, nil, "mine\n", "write", "/hum/a.md", "--draft", id); r.code != 0 {
		t.Fatalf("write: exit %d: %s", r.code, r.stdout)
	}
	mergeOne(t, srv, "/hum/a.md", "theirs\n")

	r = run(t, srv, nil, "", "sync", id)
	if r.code != apierr.ExitReread || r.errCode(t) != "MERGE_CONFLICT" {
		t.Fatalf("sync: want MERGE_CONFLICT exit 4, got %d: %s", r.code, r.stdout)
	}
	return id
}

func TestSyncClean(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n", "/hum/b.md": "b\n"})
	defer srv.Close()
	r := run(t, srv, nil, "", "draft", "new", "b only", "--paths", "/hum/b.md")
	id := r.out(t)["draft_id"].(string)
	mergeOne(t, srv, "/hum/a.md", "a2\n")

	r = run(t, srv, env{"HUM_DRAFT": id}, "", "sync", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "onto main@2") {
		t.Fatalf("sync: exit %d: %s", r.code, r.stdout)
	}
	req := srv.Requests()[len(srv.Requests())-1]
	if req.Path != "/drafts/"+id+"/rebase" || req.IdempotencyKey == "" || !strings.Contains(req.Body, `"expected_rev":0`) {
		t.Fatalf("rebase request: %+v", req)
	}
	r = run(t, srv, nil, "", "sync", id, "--to", "main@9")
	if r.code != apierr.ExitNotFound {
		t.Fatalf("bad --to: exit %d: %s", r.code, r.stdout)
	}
}

func TestResolveTakeTarget(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "base\n"})
	defer srv.Close()
	id := conflicted(t, srv)

	r := run(t, srv, nil, "", "resolve", id, "/hum/a.md", "--take", "target")
	if r.code != 0 || r.out(t)["state"] != "open" {
		t.Fatalf("resolve: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "submit", id); r.code != 0 {
		t.Fatalf("submit: exit %d: %s", r.code, r.stdout)
	}
	if got, _ := srv.MainFile("/hum/a.md"); got != "theirs\n" {
		t.Fatalf("main a.md = %q", got)
	}
}

func TestResolveTakeFile(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "base\n"})
	defer srv.Close()
	id := conflicted(t, srv)

	src := filepath.Join(t.TempDir(), "a.md")
	if err := os.WriteFile(src, []byte("merged by hand\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := run(t, srv, nil, "", "resolve", "/hum/a.md", "--draft", id, "--take", "file", "--from", src, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "take file") {
		t.Fatalf("resolve: exit %d: %s", r.code, r.stdout)
	}
	if body := srv.Requests()[len(srv.Requests())-1].Body; !strings.Contains(body, `"take":"content"`) {
		t.Fatalf("resolve body %s", body)
	}
	if r = run(t, srv, nil, "", "submit", id); r.code != 0 {
		t.Fatalf("submit: exit %d: %s", r.code, r.stdout)
	}
	if got, _ := srv.MainFile("/hum/a.md"); got != "merged by hand\n" {
		t.Fatalf("main a.md = %q", got)
	}
}

func TestResolveUsage(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	for _, args := range [][]string{
		{"resolve", "d_x", "/hum/a.md"},
		{"resolve", "d_x", "/hum/a.md", "--take", "mine"},
		{"resolve", "d_x", "--take", "target"},
		{"resolve", "d_x", "/hum/a.md", "/hum/b.md", "--take", "file", "--from", "x"},
		{"resolve", "d_x", "/hum/a.md", "--take", "target", "--from", "x"},
	} {
		r := run(t, srv, nil, "", args...)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
			t.Fatalf("%v: exit %d: %s", args, r.code, r.stdout)
		}
	}
}

func TestRm(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a", "/hum/b.md": "b", "/hum/c.md": "c"})
	defer srv.Close()
	r := run(t, srv, nil, "", "draft", "new", "drop", "--paths", "/hum/")
	id := r.out(t)["draft_id"].(string)

	r = run(t, srv, nil, "", "rm", id, "/hum/a.md", "/hum/b.md", "-m", "drop two")
	if r.code != 0 || r.out(t)["rev"] != float64(1) || len(r.out(t)["changed"].([]any)) != 2 {
		t.Fatalf("rm: exit %d: %s", r.code, r.stdout)
	}
	if body := srv.Requests()[len(srv.Requests())-1].Body; !strings.Contains(body, `"op":"delete"`) ||
		!strings.Contains(body, clienttest.Blob("a")) {
		t.Fatalf("rm body %s", body)
	}
	if r = run(t, srv, nil, "", "submit", id); r.code != 0 {
		t.Fatalf("submit: exit %d: %s", r.code, r.stdout)
	}
	if _, ok := srv.MainFile("/hum/a.md"); ok {
		t.Fatal("a.md still on main")
	}
	if _, ok := srv.MainFile("/hum/c.md"); !ok {
		t.Fatal("c.md gone")
	}

	r = run(t, srv, nil, "", "draft", "new", "drop", "--paths", "/hum/")
	id = r.out(t)["draft_id"].(string)
	r = run(t, srv, env{"HUM_DRAFT": id}, "", "rm", "/hum/a.md")
	if r.code != apierr.ExitNotFound {
		t.Fatalf("rm missing: exit %d: %s", r.code, r.stdout)
	}
	wantMissingHint(t, r, "/hum/a.md does not exist in "+id, "hum ls /hum/ --ref draft/"+id)
	if body := srv.Requests()[len(srv.Requests())-1]; body.Method != "GET" {
		t.Fatalf("rm of a missing path wrote: %s %s", body.Method, body.Path)
	}

	// A path on a concealed level reads as missing: same reply. A path
	// above the key's level without conceal stays 403 PATH_FORBIDDEN.
	srv.SetLevel("/hum/", clienttest.LevelRestricted)
	r = run(t, srv, env{"HUM_DRAFT": id}, "", "rm", "/hum/c.md")
	if r.code != apierr.ExitNotFound {
		t.Fatalf("rm concealed: exit %d: %s", r.code, r.stdout)
	}
	wantMissingHint(t, r, "/hum/c.md does not exist in "+id, "hum ls /hum/ --ref draft/"+id)
	srv.SetLevel("/hum/", clienttest.LevelInternal)
	srv.MaxLevel = clienttest.LevelPublic
	r = run(t, srv, env{"HUM_DRAFT": id}, "", "rm", "/hum/c.md")
	if r.errCode(t) != "PATH_FORBIDDEN" {
		t.Fatalf("rm above level: exit %d: %s", r.code, r.stdout)
	}
}

// wantMissingHint checks the error hum prints when a path is not in the
// draft: its own message and a hum ls hint on the draft, whether the server
// said 404 NOT_FOUND or exists:false.
func wantMissingHint(t *testing.T, r result, msg, next string) {
	t.Helper()
	if r.errCode(t) != "NOT_FOUND" {
		t.Fatalf("code: %s", r.stdout)
	}
	e := r.out(t)["error"].(map[string]any)
	if e["message"] != msg {
		t.Fatalf("message %q, want %q", e["message"], msg)
	}
	hints, _ := e["next"].([]any)
	if len(hints) != 1 || hints[0] != next {
		t.Fatalf("next %v, want [%q]", hints, next)
	}
}
