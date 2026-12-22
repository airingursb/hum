package e2e

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Exercise source selection with real git repositories, including a shallow
// clone whose missing history must not be reported as hum's full history:
// a fallback source leaves row 3 partial.
func TestRow03ImportSource(t *testing.T) {
	source := makeGitRepo(&R{T: t})
	for _, tc := range []struct {
		name string
		note string
	}{
		{name: "full", note: "hum's own repository with full history"},
		{name: "shallow", note: "module checkout is shallow"},
		{name: "non-git", note: "module root is not an available git repository"},
		{name: "override", note: "source repo from HUM_E2E_IMPORT_REPO"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HUM_E2E_IMPORT_REPO", "")
			r := &R{T: t}
			root := source
			switch tc.name {
			case "shallow":
				root = filepath.Join(t.TempDir(), "shallow")
				git(r, "", "clone", "-q", "--depth=1", "file://"+source, root)
			case "non-git", "override":
				root = t.TempDir()
			}
			if tc.name == "override" {
				t.Setenv("HUM_E2E_IMPORT_REPO", source)
			}
			got := row3ImportSource(r, root)
			if tc.name == "full" || tc.name == "override" {
				if got != source {
					t.Fatalf("source = %q, want %q", got, source)
				}
			} else {
				if got == root || strings.TrimSpace(git(r, got, "rev-list", "--count", "HEAD")) != "4" {
					t.Fatalf("fallback source %q must be a generated 4-commit repo", got)
				}
			}
			if !strings.Contains(strings.Join(r.notes, "\n"), tc.note) {
				t.Fatalf("notes %v do not explain source selection: want %q", r.notes, tc.note)
			}
			// A fallback still runs the row, but 19.7 row 3 asks for hum's
			// whole history: the row must end partial, not ok.
			fallback := tc.name == "shallow" || tc.name == "non-git"
			if fallback != (len(r.gaps) > 0) {
				t.Fatalf("gaps %v: a fallback source must record a gap, a full or chosen source none", r.gaps)
			}
		})
	}
}

// Row 3's readback lists paths with -z and reads them through one git
// cat-file --batch: non-ASCII and spaced names must come back verbatim, a
// deleted path must read as missing, and contents must be byte-exact.
func TestRow03ReadbackPaths(t *testing.T) {
	r := &R{T: t}
	dir := t.TempDir()
	git(r, "", "init", "-q", "-b", "main", dir)
	files := map[string]string{
		"文档/设计 稿.md":   "中文内容\n",
		"a b/c.txt":    "no trailing newline",
		"plain.txt":    "",
		"tab\there.md": "tab\n\n",
	}
	for p, content := range files {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(r, dir, "add", "-A")
	git(r, dir, "-c", "user.name=e2e", "-c", "user.email=e2e@example.invalid", "commit", "-q", "-m", "one")
	first := strings.TrimSpace(git(r, dir, "rev-parse", "HEAD"))
	git(r, dir, "rm", "-q", "文档/设计 稿.md")
	if err := os.WriteFile(filepath.Join(dir, "plain.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(r, dir, "add", "-A")
	git(r, dir, "-c", "user.name=e2e", "-c", "user.email=e2e@example.invalid", "commit", "-q", "-m", "two")
	second := strings.TrimSpace(git(r, dir, "rev-parse", "HEAD"))

	listed := gitPaths(r, dir, "ls-tree", "-r", "--name-only", "-z", first)
	slices.Sort(listed)
	want := slices.Sorted(maps.Keys(files))
	if !slices.Equal(listed, want) {
		t.Fatalf("ls-tree -z paths = %q, want %q", listed, want)
	}
	changed := gitPaths(r, dir, "diff-tree", "-r", "--no-commit-id", "--name-only", "-z", first, second)
	slices.Sort(changed)
	if want := []string{"plain.txt", "文档/设计 稿.md"}; !slices.Equal(changed, want) {
		t.Fatalf("diff-tree -z paths = %q, want %q", changed, want)
	}

	blobs := openGitBlobs(r, dir)
	defer blobs.close()
	for _, p := range want {
		if got, ok := blobs.read(r, first, p); !ok || got != files[p] {
			t.Fatalf("cat-file %s:%s = %q, %v; want %q", first[:12], p, got, ok, files[p])
		}
	}
	if got, ok := blobs.read(r, second, "文档/设计 稿.md"); ok {
		t.Fatalf("deleted path read as %q, want missing", got)
	}
	if got, ok := blobs.read(r, second, "plain.txt"); !ok || got != "changed\n" {
		t.Fatalf("plain.txt at second = %q, %v", got, ok)
	}
}

// A detached HEAD, as in a CI checkout, must reach the importer as a branch
// carrying the same commit and the whole history, and src must be untouched.
func TestRow03ImportBranch(t *testing.T) {
	t.Setenv("HUM_E2E_IMPORT_BRANCH", "")
	r := &R{T: t}
	src := makeGitRepo(r)
	head := strings.TrimSpace(git(r, src, "rev-parse", "HEAD"))
	attached := strings.TrimSpace(git(r, src, "rev-parse", "--abbrev-ref", "HEAD"))

	if got, branch := row3ImportBranch(r, src); got != src || branch != attached {
		t.Fatalf("attached HEAD: got (%q, %q), want (%q, %q)", got, branch, src, attached)
	}

	git(r, src, "checkout", "-q", "--detach", "HEAD")
	before := git(r, src, "for-each-ref")
	got, branch := row3ImportBranch(r, src)
	if got == src || branch != "e2e-import" {
		t.Fatalf("detached HEAD: got (%q, %q), want a temporary repo with branch e2e-import", got, branch)
	}
	if tip := strings.TrimSpace(git(r, got, "rev-parse", "refs/heads/"+branch)); tip != head {
		t.Fatalf("e2e-import points at %s, want %s", tip, head)
	}
	if n := strings.TrimSpace(git(r, got, "rev-list", "--count", branch)); n != "4" {
		t.Fatalf("e2e-import has %s commits, want all 4", n)
	}
	if after := git(r, src, "for-each-ref"); after != before {
		t.Fatalf("source refs changed:\n%s\nwant:\n%s", after, before)
	}

	t.Setenv("HUM_E2E_IMPORT_BRANCH", "main")
	if got, branch := row3ImportBranch(r, src); got != src || branch != "main" {
		t.Fatalf("HUM_E2E_IMPORT_BRANCH: got (%q, %q), want (%q, main)", got, branch, src)
	}
}
