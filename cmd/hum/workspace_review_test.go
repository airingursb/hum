package main

// Workspace cases from the #86 review: unreadable paths are not deletes,
// nothing is written through symlinked directories, files outside the
// index are not overwritten by hum sync, new files the server would refuse
// are left out up front, and the index is read again under the lock.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// fakeCommit puts files on the fake's main as another writer would:
// path -> content, "" deletes.
func fakeCommit(t *testing.T, srv *clienttest.Server, files map[string]string) {
	t.Helper()
	ctx := context.Background()
	c := client.New(srv.URL, clienttest.Key)
	var paths []string
	for p := range files {
		paths = append(paths, p)
	}
	d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "other writer", Paths: paths}, "")
	if err != nil {
		t.Fatal(err)
	}
	var changes []client.Change
	for p, content := range files {
		ch := client.Change{Path: p}
		old, had := srv.MainFile(p)
		switch {
		case content == "":
			b := clienttest.Blob(old)
			ch.Op, ch.BaseBlob = "delete", &b
		case had:
			b := clienttest.Blob(old)
			ch.Op, ch.BaseBlob, ch.ContentB64 = "modify", &b, client.InlineContent([]byte(content))
		default:
			ch.Op, ch.ContentB64 = "add", client.InlineContent([]byte(content))
		}
		changes = append(changes, ch)
	}
	r, err := c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: d.Rev, Changes: changes}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Merge(ctx, d.DraftID, r.Rev, ""); err != nil {
		t.Fatal(err)
	}
}

func sentChanges(srv *clienttest.Server, from int) bool {
	for _, q := range srv.Requests()[from:] {
		if strings.HasSuffix(q.Path, "/changes") || q.Path == "/drafts" && q.Method == "POST" {
			return true
		}
	}
	return false
}

// A file the scan cannot read (a locked file, EMFILE) is not a delete:
// status lists it as unreadable, and write, sync and submit refuse.
func TestWorkspaceUnreadableIsNotDeleted(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n", "/hum/b.md": "b\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)
	// b.md changes on disk, so the scan has to read it, and the read fails
	writeFileT(t, filepath.Join(dir, "b.md"), "B!\n")
	writeFileT(t, filepath.Join(dir, "a.md"), "A\n")
	orig := readFile
	readFile = func(p string) ([]byte, error) {
		if filepath.Base(p) == "b.md" {
			return nil, errors.New("too many open files")
		}
		return orig(p)
	}
	defer func() { readFile = orig }()

	r := run(t, srv, env{wdKey: dir}, "", "status")
	out := r.out(t)
	if got := statusPaths(t, out); !sameMap(got, map[string]string{"/hum/a.md": "modified"}) {
		t.Fatalf("status changes = %v (b.md must not be deleted)", got)
	}
	if u := out["unreadable"].([]any); len(u) != 1 || u[0].(map[string]any)["path"] != "/hum/b.md" {
		t.Fatalf("unreadable = %v", out["unreadable"])
	}
	n := len(srv.Requests())
	for _, cmd := range []string{"write", "sync", "submit"} {
		r := run(t, srv, env{wdKey: dir}, "", cmd)
		if r.code != apierr.ExitUsage || r.errCode(t) != string(apierr.InvalidArgument) || !strings.Contains(r.stdout, "/hum/b.md") {
			t.Fatalf("%s with an unreadable file: %d %s", cmd, r.code, r.stdout)
		}
	}
	if sentChanges(srv, n) {
		t.Fatal("a write went out while a file could not be read")
	}
	readFile = orig
	if r := run(t, srv, env{wdKey: dir}, "", "write"); r.code != 0 {
		t.Fatalf("write once readable: %s", r.stdout)
	}
}

// An indexed path that is neither a file nor gone (a directory in its
// place is a delete; a FIFO is not content) is reported, not deleted.
func TestWorkspaceIndexedPathReplaced(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n", "/hum/d.md": "d\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)
	if err := os.Remove(filepath.Join(dir, "d.md")); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, filepath.Join(dir, "d.md", "x.md"), "x\n") // a directory took d.md's place
	got := statusPaths(t, run(t, srv, env{wdKey: dir}, "", "status").out(t))
	if !sameMap(got, map[string]string{"/hum/d.md": "deleted", "/hum/d.md/x.md": "added"}) {
		t.Fatalf("status = %v", got)
	}
}

func TestCheckRel(t *testing.T) {
	for _, bad := range []string{"", "/etc/passwd", "../x", "a/../../x", "a/./b", "a//b", ".git/config", "a/.GIT/x",
		".hum/local/state.json", "sub/.hum/local/x", `a\b`} {
		if err := checkRel(bad); err == nil {
			t.Errorf("checkRel(%q) = nil", bad)
		}
	}
	for _, ok := range []string{"a", "a/b.go", ".hum/merge.yaml", ".gitignore", "x/.hum/review.yaml"} {
		if err := checkRel(ok); err != nil {
			t.Errorf("checkRel(%q) = %v", ok, err)
		}
	}
}

// Nothing is written or removed through a symlinked directory, or outside
// the root by a path the server sent.
func TestWorkspaceNoWriteThroughSymlink(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a/x.md": "x\n", "/hum/b.md": "b\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)
	outside := t.TempDir()
	writeFileT(t, filepath.Join(outside, "x.md"), "outside\n")
	if err := os.RemoveAll(filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	w, err := findWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"a/x.md", "a/new.md", "../escape.md"} {
		if _, _, err := w.placeFile(rel, []byte("evil\n"), "file"); err == nil {
			t.Errorf("placeFile(%s) went through", rel)
		}
	}
	if err := w.removeFile("a/x.md"); err == nil {
		t.Error("removeFile through a symlink went through")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape.md")); err == nil {
		t.Error("escape.md was written outside the root")
	}

	// upstream changes a/x.md and adds a/new.md: the sync must not write
	// them into the symlinked directory, reports them as in_the_way, and
	// places the rest (c.md)
	fakeCommit(t, srv, map[string]string{"/hum/a/x.md": "x upstream\n", "/hum/a/new.md": "new\n", "/hum/c.md": "c\n"})
	r := run(t, srv, env{wdKey: dir}, "", "sync")
	if r.code != apierr.ExitReread || r.errCode(t) != string(apierr.MergeConflict) ||
		strings.Count(r.stdout, `"kind":"in_the_way"`) != 2 || !strings.Contains(r.stdout, "symlink") {
		t.Fatalf("sync through a symlinked dir: %d %s", r.code, r.stdout)
	}
	if got := readFileT(t, filepath.Join(outside, "x.md")); got != "outside\n" {
		t.Fatalf("file behind the symlink = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(outside, "new.md")); err == nil {
		t.Fatal("new.md was written behind the symlink")
	}
	if got := readFileT(t, filepath.Join(dir, "c.md")); got != "c\n" {
		t.Fatalf("c.md = %q: the rest of the sync did not go on", got)
	}
	// the same again while the link is there
	if r := run(t, srv, env{wdKey: dir}, "", "sync"); r.errCode(t) != string(apierr.MergeConflict) {
		t.Fatalf("second sync with the link: %d %s", r.code, r.stdout)
	}
	// once the link is gone the next sync places both
	if err := os.Remove(filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	r = run(t, srv, env{wdKey: dir}, "", "sync")
	if r.code != 0 || readFileT(t, filepath.Join(dir, "a", "x.md")) != "x upstream\n" || readFileT(t, filepath.Join(dir, "a", "new.md")) != "new\n" {
		t.Fatalf("sync after removing the link: %d %s", r.code, r.stdout)
	}
	if st := run(t, srv, env{wdKey: dir}, "", "status").out(t); len(st["changes"].([]any)) != 0 || len(st["conflicts"].([]any)) != 0 {
		t.Fatalf("status after the link is gone: %v", st)
	}
}

// An ignored local file at a path upstream adds is kept: the sync reports
// it, keeps the other side under .hum/local/conflicts/, and places the
// file once the local one is moved away. hum write never sends it.
func TestWorkspaceSyncKeepsIgnoredFile(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n", "/hum/.gitignore": "secret.txt\nbuild/\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)
	writeFileT(t, filepath.Join(dir, "secret.txt"), "mine\n")
	writeFileT(t, filepath.Join(dir, "build", "keep.o"), "obj\n")
	fakeCommit(t, srv, map[string]string{"/hum/secret.txt": "theirs\n", "/hum/build": "a file named build\n"})

	r := run(t, srv, env{wdKey: dir}, "", "sync")
	if r.code != apierr.ExitReread || r.errCode(t) != string(apierr.MergeConflict) {
		t.Fatalf("sync: %d %s", r.code, r.stdout)
	}
	if !strings.Contains(r.stdout, `"in_the_way"`) {
		t.Fatalf("sync report: %s", r.stdout)
	}
	if got := readFileT(t, filepath.Join(dir, "secret.txt")); got != "mine\n" {
		t.Fatalf("secret.txt = %q", got)
	}
	if got := readFileT(t, filepath.Join(dir, "build", "keep.o")); got != "obj\n" {
		t.Fatalf("build/keep.o = %q", got)
	}
	if got := readFileT(t, filepath.Join(dir, ".hum/local/conflicts/secret.txt.target")); got != "theirs\n" {
		t.Fatalf("target side = %q", got)
	}
	st := run(t, srv, env{wdKey: dir}, "", "status").out(t)
	if len(st["changes"].([]any)) != 0 || len(st["conflicts"].([]any)) != 2 {
		t.Fatalf("status after sync: %v", st)
	}
	n := len(srv.Requests())
	if r := run(t, srv, env{wdKey: dir}, "", "write"); r.code != 0 || sentChanges(srv, n) {
		t.Fatalf("write sent the ignored file: %d %s", r.code, r.stdout)
	}
	// moved away: the next sync places the upstream file
	if err := os.Rename(filepath.Join(dir, "secret.txt"), filepath.Join(dir, "secret.mine")); err != nil {
		t.Fatal(err)
	}
	r = run(t, srv, env{wdKey: dir}, "", "sync")
	if got := readFileT(t, filepath.Join(dir, "secret.txt")); got != "theirs\n" {
		t.Fatalf("secret.txt after moving the local one away = %q (%s)", got, r.stdout)
	}
	st = run(t, srv, env{wdKey: dir}, "", "status").out(t)
	if c := st["conflicts"].([]any); len(c) != 1 || c[0] != "/hum/build" {
		t.Fatalf("conflicts after the move: %v", c)
	}
}

// Pathless hum write leaves out new files the server would refuse and
// says why, instead of failing a batch; status counts untracked files.
func TestWorkspaceWriteLeavesOutBadNames(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)
	writeFileT(t, filepath.Join(dir, "ok.md"), "ok\n")
	writeFileT(t, filepath.Join(dir, `back\slash.md`), "x\n")
	writeFileT(t, filepath.Join(dir, "ctl\x01.md"), "x\n")
	writeFileT(t, filepath.Join(dir, "A.md"), "case\n")
	leftOut := 3
	if runtime.GOOS != "darwin" {
		writeFileT(t, filepath.Join(dir, "e\u0301.md"), "nfd\n") // NFD name
		leftOut++
	}
	if err := os.WriteFile(filepath.Join(dir, "big.bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(dir, "big.bin"), maxUpload+1); err != nil { // sparse
		t.Fatal(err)
	}
	st := run(t, srv, env{wdKey: dir}, "", "status").out(t)
	if st["untracked"].(float64) != 2 { // ok.md and A.md
		t.Fatalf("untracked = %v (%v)", st["untracked"], st["changes"])
	}
	if lo := st["left_out"].([]any); len(lo) != leftOut {
		t.Fatalf("left_out = %v", lo)
	}
	r := run(t, srv, env{wdKey: dir}, "", "write", "-m", "new files")
	if r.code != 0 {
		t.Fatalf("write: %d %s", r.code, r.stdout)
	}
	ws := r.out(t)["workspace"].(map[string]any)
	if w := ws["written"].([]any); len(w) != 1 || w[0] != "/hum/ok.md" {
		t.Fatalf("written = %v", w)
	}
	if s := ws["skipped"].([]any); len(s) != leftOut+1 { // and A.md: case collision
		t.Fatalf("skipped = %v", s)
	}
	// submit refuses while files are left out
	if r := run(t, srv, env{wdKey: dir}, "", "submit"); r.code == 0 {
		t.Fatalf("submit with files left out: %s", r.stdout)
	}
}

// The index is read again once the lock is held.
func TestWorkspaceLockReloadsIndex(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)
	early, err := findWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := findWorkspace(dir)
	other.st.Draft = "d_other"
	if err := other.save(); err != nil {
		t.Fatal(err)
	}
	if err := early.lock(); err != nil {
		t.Fatal(err)
	}
	defer early.unlock()
	if early.st.Draft != "d_other" {
		t.Fatalf("draft after lock = %q, want the saved one", early.st.Draft)
	}
	if _, err := os.Stat(filepath.Join(dir, ".hum/local/state.json")); errors.Is(err, fs.ErrNotExist) {
		t.Fatal("index gone")
	}
}
