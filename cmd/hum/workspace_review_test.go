package main

// Workspace cases from the #86 review: unreadable paths are not deletes,
// files outside the
// index are not overwritten by hum sync, and the index is read again under the lock.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
