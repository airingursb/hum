package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestIgnoreRules(t *testing.T) {
	ig := newIgnorer()
	for _, l := range []string{"# comment", "", "*.log", "!keep.log", "build/", "/top.txt", "docs/**/gen", "a/*.tmp", "\\#hash"} {
		if r, ok := parseIgnoreLine("", l); ok {
			ig.rules = append(ig.rules, r)
		}
	}
	if r, ok := parseIgnoreLine("sub", "local.txt"); ok {
		ig.rules = append(ig.rules, r)
	}
	cases := []struct {
		path  string
		dir   bool
		want  bool
		under bool // ignoredPath (through a directory)
	}{
		{"x.log", false, true, true},
		{"deep/x.log", false, true, true},
		{"keep.log", false, false, false},
		{"build", true, true, true},
		{"build", false, false, false}, // a file named build is not the build/ directory
		{"src/build/out.o", false, false, true},
		{"top.txt", false, true, true},
		{"sub/top.txt", false, false, false},
		{"docs/gen", true, true, true},
		{"docs/a/b/gen", true, true, true},
		{"a/x.tmp", false, true, true},
		{"a/b/x.tmp", false, false, false},
		{"#hash", false, true, true},
		{"sub/local.txt", false, true, true},
		{"local.txt", false, false, false},
		{"main.go", false, false, false},
	}
	for _, c := range cases {
		if got := ig.ignored(c.path, c.dir); got != c.want {
			t.Errorf("ignored(%q, dir=%v) = %v, want %v", c.path, c.dir, got, c.want)
		}
		if !c.dir {
			if got := ig.ignoredPath(c.path); got != c.under {
				t.Errorf("ignoredPath(%q) = %v, want %v", c.path, got, c.under)
			}
		}
	}
}

func TestSymlinkInside(t *testing.T) {
	for _, c := range []struct {
		rel, target string
		want        bool
	}{
		{"a/link", "b.txt", true},
		{"a/link", "../b.txt", true},
		{"a/link", "../../etc/passwd", false},
		{"link", "/etc/passwd", false},
		{"link", "", false},
		{"a/b/link", "../../x", true},
	} {
		if got := symlinkInside(c.rel, c.target); got != c.want {
			t.Errorf("symlinkInside(%q, %q) = %v", c.rel, c.target, got)
		}
	}
}

func TestHasMarkers(t *testing.T) {
	if !hasMarkers([]byte("a\n<<<<<<< draft\nx\n=======\ny\n>>>>>>> target\n")) || !hasMarkers([]byte("<<<<<<< draft\n")) {
		t.Fatal("markers not found")
	}
	if hasMarkers([]byte("a <<<<<<< b\n")) || hasMarkers([]byte("plain\n")) {
		t.Fatal("false marker")
	}
}

// fakeWS checks out the fake's files into a temp dir and returns it.
func fakeWS(t *testing.T, srv *clienttest.Server) string {
	t.Helper()
	tmp := t.TempDir()
	r := run(t, srv, env{wdKey: tmp}, "", "checkout", "/hum/", "--dir", "w")
	if r.code != 0 {
		t.Fatalf("checkout: %d %s", r.code, r.stdout)
	}
	return filepath.Join(tmp, "w")
}

func TestWorkspaceSameSecondEdit(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "aaaa\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)
	p := filepath.Join(dir, "a.md")
	fi, _ := os.Stat(p)
	// same size, same mtime as at checkout: only the racy-second rule
	// (10.3) finds it
	if err := os.WriteFile(p, []byte("bbbb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	r := run(t, srv, env{wdKey: dir}, "", "status")
	if ch := r.out(t)["changes"].([]any); len(ch) != 1 {
		t.Fatalf("same-second edit missed: %s", r.stdout)
	}
	// once the index is older than the file's second, size+mtime is trusted
	w, err := findWorkspace(dir)
	if err != nil || w == nil {
		t.Fatal(err)
	}
	old := fi.ModTime().Add(-time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := w.scan(); err != nil { // records Seen for bbbb at the old mtime
		t.Fatal(err)
	}
	if f := w.st.Files["a.md"]; f.Seen == nil || f.Seen.Blob != clienttest.Blob("bbbb\n") {
		t.Fatalf("seen = %+v", f.Seen)
	}
}

func TestWorkspaceErrors(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n"})
	defer srv.Close()
	tmp := t.TempDir()
	if r := run(t, srv, env{wdKey: tmp}, "", "status"); r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
		t.Fatalf("status outside a workspace: %d %s", r.code, r.stdout)
	}
	if r := run(t, srv, env{wdKey: tmp}, "", "write"); r.code != apierr.ExitUsage {
		t.Fatalf("write outside a workspace: %d %s", r.code, r.stdout)
	}
	if r := run(t, srv, env{wdKey: tmp}, "", "checkout", "hum/", "--dir", "x"); r.code != apierr.ExitUsage {
		t.Fatalf("relative prefix: %d %s", r.code, r.stdout)
	}
	if err := os.WriteFile(filepath.Join(tmp, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, srv, env{wdKey: tmp}, "", "checkout", "/hum/", "--dir", tmp); r.code != apierr.ExitUsage {
		t.Fatalf("non-empty dir: %d %s", r.code, r.stdout)
	}
	dir := fakeWS(t, srv)
	if r := run(t, srv, env{wdKey: dir}, "", "write", "--from", "x"); r.code != apierr.ExitUsage {
		t.Fatalf("write --from without a path: %d %s", r.code, r.stdout)
	}
	if r := run(t, srv, env{wdKey: dir}, "", "diff", "--patch"); r.code != apierr.ExitUsage {
		t.Fatalf("diff --patch in a workspace: %d %s", r.code, r.stdout)
	}
	// .hum/local is never scanned
	if err := os.WriteFile(filepath.Join(dir, ".hum/local/extra"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, srv, env{wdKey: dir}, "", "status"); len(r.out(t)["changes"].([]any)) != 0 {
		t.Fatalf(".hum/local scanned: %s", r.stdout)
	}
}
