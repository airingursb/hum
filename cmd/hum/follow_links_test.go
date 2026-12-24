package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// Third review round of hum follow links (B1): names a file system folds
// together, the check of every link once a batch is placed, links that
// cannot be read, and no Pending left by a refused batch.

func symModes(paths ...string) map[string]string {
	m := map[string]string{}
	for _, p := range paths {
		m[p] = "symlink"
	}
	return m
}

// withFolding makes the probe of dir answer folds for the test.
func withFolding(t *testing.T, folds bool) {
	old := followNamesFold
	followNamesFold = func(*follower) (bool, error) { return folds, nil }
	t.Cleanup(func() { followNamesFold = old })
}

// TestFollowRefusesCaseFoldedLinkChain is B1: l -> D/x/.. with d/x -> ..
// in the same tree. Byte for byte D/x is a directory (and l resolves to D,
// inside); on a file system that folds names D/x is the link d/x, so l is
// the root's parent. It is refused whether or not dir's file system is
// found to fold, in one tree and across two merges, and nothing is placed.
func TestFollowRefusesCaseFoldedLinkChain(t *testing.T) {
	for _, folds := range []bool{true, false} {
		name := "case-sensitive"
		if folds {
			name = "folding"
		}
		t.Run(name+"/one tree", func(t *testing.T) {
			withFolding(t, folds)
			fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n", kb + "d/f.md": "f\n"})
			fx.srv.Commit(map[string]*string{kb + "d/x": clienttest.Str(".."), kb + "l": clienttest.Str("D/x/..")},
				symModes(kb+"d/x", kb+"l"))
			r := fx.once(t)
			if r.code == 0 || !strings.Contains(r.stdout, "resolves outside") || !strings.Contains(r.stdout, `l is a link to \"D/x/..\"`) {
				t.Fatalf("exit %d %s %s", r.code, r.stdout, r.stderr)
			}
			for _, rel := range []string{"l", "d/x", "a.md"} {
				if _, err := os.Lstat(filepath.Join(fx.dir, rel)); err == nil {
					t.Errorf("%s placed although the tree was refused", rel)
				}
			}
			if _, err := os.Stat(fx.state); err == nil {
				if st := fx.readState(t); st.Pending != nil {
					t.Errorf("refused batch left pending %+v", st.Pending)
				}
			}
		})
		t.Run(name+"/two merges", func(t *testing.T) {
			withFolding(t, folds)
			fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n", kb + "d/f.md": "f\n"})
			fx.srv.Commit(map[string]*string{kb + "d/x": clienttest.Str("..")}, symModes(kb+"d/x"))
			fx.mustOnce(t)
			fx.srv.Commit(map[string]*string{kb + "l": clienttest.Str("D/x/..")}, symModes(kb+"l"))
			f, _ := newFollower(t, fx)
			err := f.update(context.Background())
			if err == nil || !strings.Contains(err.Error(), "resolves outside") {
				t.Fatalf("update: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(fx.dir, "l")); err == nil {
				t.Error("l placed")
			}
			if st := fx.readState(t); st.Pending != nil {
				t.Errorf("refused update left pending %+v", st.Pending)
			}
		})
	}
}

// TestFollowRefusedLinkLeavesNoPending: the paths of a refused batch are
// not taken as hum's at the next start. A file someone then puts at the
// refused link's path is reported as not written by hum, not replaced.
func TestFollowRefusedLinkLeavesNoPending(t *testing.T) {
	fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n", kb + "d/f.md": "f\n"})
	fx.srv.Commit(map[string]*string{kb + "d/x": clienttest.Str("..")}, symModes(kb+"d/x"))
	fx.mustOnce(t)
	fx.srv.Commit(map[string]*string{kb + "l": clienttest.Str("d/x/..")}, symModes(kb+"l"))
	if r := fx.once(t); r.code == 0 || !strings.Contains(r.stdout, "resolves outside") {
		t.Fatalf("exit %d %s", r.code, r.stdout)
	}
	if st := fx.readState(t); st.Pending != nil {
		t.Fatalf("refused batch left pending %+v", st.Pending)
	}
	mine := filepath.Join(fx.dir, "l")
	if err := os.WriteFile(mine, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := fx.once(t)
	if r.code == 0 || !strings.Contains(r.stdout, "did not write") {
		t.Fatalf("exit %d %s", r.code, r.stdout)
	}
	if b, err := os.ReadFile(mine); err != nil || string(b) != "mine\n" {
		t.Errorf("someone's file at l: %q %v", b, err)
	}
}

// TestFollowLinkUnreadable: a link of main on disk that cannot be read is
// refused like one that leaves the directory, not left out of the check.
func TestFollowLinkUnreadable(t *testing.T) {
	fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n", kb + "d/f.md": "f\n"})
	fx.srv.Commit(map[string]*string{kb + "d/x": clienttest.Str("..")}, symModes(kb+"d/x"))
	fx.mustOnce(t)
	old := followReadlink
	t.Cleanup(func() { followReadlink = old })
	followReadlink = func(p string) (string, error) {
		if filepath.Base(p) == "x" {
			return "", &os.PathError{Op: "readlink", Path: p, Err: syscall.EIO}
		}
		return old(p)
	}
	fx.srv.Commit(map[string]*string{kb + "l": clienttest.Str("d/x/a.md")}, symModes(kb+"l"))
	f, _ := newFollower(t, fx)
	err := f.update(context.Background())
	if err == nil || !strings.Contains(err.Error(), "reading the link") {
		t.Fatalf("update: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fx.dir, "l")); err == nil {
		t.Error("l placed")
	}
	if st := fx.readState(t); st.Pending != nil {
		t.Errorf("refused update left pending %+v", st.Pending)
	}
	followReadlink = old
	f, _ = newFollower(t, fx)
	if err := f.update(context.Background()); err != nil {
		t.Fatalf("readable again: %v", err)
	}
	if followReadLocal(t, fx.dir, "l") != "a\n" {
		t.Error("l not placed once readable")
	}
}

// TestFollowVerifyLinksOnDisk is the check after a batch of links is
// placed. The disk is what a folding file system would show after B1's
// order (l placed before d/x): the link D -> d stands in for the file
// system taking D as d. The file system resolves l outside, so the links of
// the batch are removed again.
func TestFollowVerifyLinksOnDisk(t *testing.T) {
	setup := func(t *testing.T, links map[string]string) (*follower, string) {
		fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n"})
		f, _ := newFollower(t, fx)
		if err := os.MkdirAll(filepath.Join(fx.dir, "d"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fx.dir, "a.md"), []byte("a\n"), 0o444); err != nil {
			t.Fatal(err)
		}
		for rel, target := range links {
			if err := os.Symlink(target, filepath.Join(fx.dir, filepath.FromSlash(rel))); err != nil {
				t.Fatal(err)
			}
		}
		return f, fx.dir
	}
	sym := followFile{Type: "symlink", Mode: "symlink"}
	exists := func(dir, rel string) bool {
		_, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel)))
		return err == nil
	}

	t.Run("folded name resolves outside", func(t *testing.T) {
		f, dir := setup(t, map[string]string{"D": "d", "d/x": "..", "l": "D/x/.."})
		final := map[string]followFile{"a.md": {Type: "file"}, "d/x": sym, "l": sym}
		err := f.verifyLinks(final, []string{"l", "d/x"})
		if err == nil || !strings.Contains(err.Error(), "resolves outside") || !strings.Contains(err.Error(), `l is a link to "D/x/.."`) {
			t.Fatalf("verifyLinks: %v", err)
		}
		if exists(dir, "l") || exists(dir, "d/x") {
			t.Error("links of the batch not removed")
		}
		if !exists(dir, "D") || !exists(dir, "a.md") {
			t.Error("removed more than the batch")
		}
	})
	t.Run("inside", func(t *testing.T) {
		f, dir := setup(t, map[string]string{"d/x": "..", "l": "d/x/a.md", "root": "d/x"})
		final := map[string]followFile{"a.md": {Type: "file"}, "d/x": sym, "l": sym, "root": sym}
		if err := f.verifyLinks(final, []string{"d/x", "l", "root"}); err != nil {
			t.Fatal(err)
		}
		if !exists(dir, "l") || !exists(dir, "d/x") || !exists(dir, "root") {
			t.Error("links removed")
		}
	})
	t.Run("dangling", func(t *testing.T) {
		f, _ := setup(t, map[string]string{"ok": "nope/../a.md", "m": "missing.md"})
		final := map[string]followFile{"ok": sym, "m": sym}
		if err := f.verifyLinks(final, []string{"m", "ok"}); err != nil {
			t.Fatal(err)
		}
		f, dir := setup(t, map[string]string{"bad": "nope/../../x"})
		err := f.verifyLinks(map[string]followFile{"bad": sym}, []string{"bad"})
		if err == nil || !strings.Contains(err.Error(), "resolves outside") || exists(dir, "bad") {
			t.Fatalf("verifyLinks: %v", err)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		f, dir := setup(t, map[string]string{"l": "a.md"})
		old := followReadlink
		t.Cleanup(func() { followReadlink = old })
		followReadlink = func(p string) (string, error) {
			return "", &os.PathError{Op: "readlink", Path: p, Err: syscall.EIO}
		}
		err := f.verifyLinks(map[string]followFile{"l": sym}, []string{"l"})
		if err == nil || !strings.Contains(err.Error(), "reading the link") || exists(dir, "l") {
			t.Fatalf("verifyLinks: %v", err)
		}
	})
}

// TestFollowFetchOneSizeFallback: a download is limited to the size of the
// listing, and to the size of the read itself when the listing had none.
func TestFollowFetchOneSizeFallback(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	f, _ := newFollower(t, fx)
	data := "0123456789"
	blob := clienttest.Blob(data)
	fr := client.FileResult{Path: kb + "x.bin", Exists: true, Blob: blob, Size: int64(len(data)), Content: clienttest.Str(data)}
	var got int64
	put := func(_ string, r io.Reader, size int64) error {
		got = size
		_, err := io.Copy(io.Discard, r)
		return err
	}
	if err := f.fetchOne(context.Background(), "main@1", fr, blob, "x.bin", put); err != nil || got != int64(len(data)) {
		t.Errorf("no size listed: limit %d %v, want the read's %d", got, err, len(data))
	}
	f.sizes[blob] = 4
	if err := f.fetchOne(context.Background(), "main@1", fr, blob, "x.bin", put); err != nil || got != 4 {
		t.Errorf("size listed: limit %d %v, want 4", got, err)
	}

	// placed for real: more bytes than the read said is refused
	delete(f.sizes, blob)
	if err := os.MkdirAll(fx.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	long := data + "and more"
	fr.Content, fr.Blob = clienttest.Str(long), clienttest.Blob(long)
	want := followFile{Type: "file", Mode: "file", Blob: clienttest.Blob(long)}
	err := f.fetchOne(context.Background(), "main@1", fr, want.Blob, "x.bin",
		func(rel string, r io.Reader, size int64) error { return f.place(rel, want, r, size) })
	if err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("fetchOne: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fx.dir, "x.bin")); err == nil {
		t.Error("x.bin placed")
	}
}
