package e2e

import (
	"path/filepath"
	"strings"
	"testing"
)

// Exercise source selection with real git repositories, including a shallow
// clone whose missing history must not be reported as hum's full history.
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
		})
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
