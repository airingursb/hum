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
