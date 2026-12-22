package gitbridge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// admin is at max_level 1, the KeyDefault of core.DefaultLevelConfig: what a
// key gets in the default deployment when it does not ask for a level.
var admin = core.Caller{KeyID: "k_test", Principal: "user:test", Ops: []core.Op{core.OpAdmin, core.OpRead}, Paths: []string{"/"}, MaxLevel: 1}

// buildSourceRepo makes a repo exercising the import edge cases of 12.2:
// exec bit flips, symlinks, empty commits, file <-> directory, a gitlink, a
// merge with side commits and a merge of unrelated history (second root).
func buildSourceRepo(t *testing.T) *testRepo {
	r := newTestRepo(t)
	r.write("README.md", "hello\n")
	r.write("docs/a.md", "a\n")
	r.write("src/main.go", "package main\n")
	r.commit("init")

	r.write("run.sh", "#!/bin/sh\necho hi\n")
	os.Chmod(filepath.Join(r.dir, "run.sh"), 0o755)
	if err := os.Symlink("docs/a.md", filepath.Join(r.dir, "link")); err != nil {
		t.Fatal(err)
	}
	r.commit("feat: exec and symlink")

	os.Chmod(filepath.Join(r.dir, "run.sh"), 0o644)
	r.commit("chore: drop exec bit")
	r.commit("empty commit")

	// file -> directory
	os.Remove(filepath.Join(r.dir, "docs/a.md"))
	r.write("docs/a.md/inner.md", "now a dir\n")
	r.commit("docs: a.md becomes a directory")

	// gitlink (submodule pointer) without a .gitmodules checkout
	d := r.date()
	gitIn(t, r.dir, nil, d, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",vendor/lib")
	gitIn(t, r.dir, nil, d, "commit", "-q", "-m", "add submodule pointer")

	// side branch with two commits, merged with --no-ff
	r.git("checkout", "-q", "-b", "side")
	r.write("side.txt", "one\n")
	r.commit("side 1")
	r.write("side.txt", "two\n")
	r.commit("side 2")
	r.git("checkout", "-q", "main")
	r.write("README.md", "hello\nworld\n")
	r.commit("readme")
	d = r.date()
	gitIn(t, r.dir, nil, d, "merge", "-q", "--no-ff", "-m", "Merge branch side", "side")

	// unrelated history
	r.git("checkout", "-q", "--orphan", "other")
	r.git("rm", "-rq", "--cached", ".")
	for _, p := range []string{"README.md", "docs", "src", "run.sh", "link", "side.txt"} {
		os.RemoveAll(filepath.Join(r.dir, p))
	}
	r.write("other/x.txt", "x\n")
	gitIn(t, r.dir, nil, r.date(), "add", "other/x.txt")
	gitIn(t, r.dir, nil, r.date(), "commit", "-q", "-m", "other root")
	r.git("checkout", "-q", "-f", "main")
	gitIn(t, r.dir, nil, r.date(), "merge", "-q", "--allow-unrelated-histories", "-m", "Merge unrelated", "other")

	// directory -> file, delete
	os.RemoveAll(filepath.Join(r.dir, "docs/a.md"))
	r.write("docs/a.md", "a file again\n")
	os.Remove(filepath.Join(r.dir, "src/main.go"))
	r.commit("dir back to file, delete src")
	return r
}

func newBridge(t *testing.T, fc Core) *Bridge {
	return New(fc, Config{WorkDir: t.TempDir(), Committer: Identity{Name: "hum", Email: "hum@noreply.example.com"}})
}

func TestImportFidelity(t *testing.T) {
	src := buildSourceRepo(t)
	fc := newFakeCore()
	fc.addRepo("hum")
	b := newBridge(t, fc)
	var progress []ImportProgress
	res, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir,
		Progress: func(p ImportProgress) { progress = append(progress, p) }})
	if err != nil {
		t.Fatal(err)
	}
	chain := strings.Fields(src.git("rev-list", "--first-parent", "--reverse", "main"))
	if res.CommitsImported != len(chain) || len(fc.lines["legacy/hum"].sets) != len(chain) {
		t.Fatalf("imported %d, legacy %d, chain %d", res.CommitsImported, len(fc.lines["legacy/hum"].sets), len(chain))
	}
	if res.TreeMismatches != 0 || res.SourceHead != chain[len(chain)-1] || res.LegacyRef != "legacy/hum" {
		t.Fatalf("result %+v", res)
	}
	if res.NotRebuildable != 0 {
		t.Fatalf("%d commits not rebuildable", res.NotRebuildable)
	}
	if len(progress) != len(chain) || progress[len(progress)-1].Done != len(chain) {
		t.Fatalf("progress %+v", progress)
	}
	// Side commits: side 1, side 2, other root -> relation 2.
	sides := 0
	for _, g := range fc.gitmap {
		if g.Relation == core.GitSideMerge {
			sides++
		}
	}
	if sides != 3 || res.SideCommitsMapped != 3 {
		t.Fatalf("side commits %d / %d", sides, res.SideCommitsMapped)
	}
	// Each side commit's metadata went to core and rebuilds the same sha.
	for sha, g := range fc.gitmap {
		if g.Relation != core.GitSideMerge {
			continue
		}
		m, ok := fc.sideMeta[sha]
		if !ok {
			t.Fatalf("no SideCommitMeta for side commit %s", Hex(sha))
		}
		c := Commit{Tree: m.TreeSHA, Parents: m.Parents, ExtraHeaders: m.ExtraHeaders, Message: m.RawMessage,
			Author:    Signature{Name: m.AuthorName, Email: m.AuthorEmail, When: m.AuthorTime.Unix(), TZ: m.AuthorTZ},
			Committer: Signature{Name: m.CommitterName, Email: m.CommitterEmail, When: m.CommitterTime.Unix(), TZ: m.CommitterTZ}}
		if c.ID() != sha {
			t.Fatalf("side commit %s rebuilds as %s", Hex(sha), Hex(c.ID()))
		}
	}
	// Every legacy version has exactly the files of its commit, with the
	// same tree hash (acceptance 3), and the diff matches git diff-tree.
	for i, sha := range chain {
		want := src.git("rev-parse", sha+"^{tree}")
		tr, _, err := coreTree(context.Background(), fc, admin, "legacy/hum@"+strconv.Itoa(i+1), "/hum/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := tr.Hash(); Hex(got) != want {
			t.Fatalf("commit %d %s: tree %s want %s", i, sha, Hex(got), want)
		}
		args := []string{"diff-tree", "-r", "--no-renames", "--no-commit-id", "--name-status"}
		if i == 0 {
			args = append(args, "--root", sha)
		} else {
			args = append(args, chain[i-1], sha)
		}
		var wantPaths, gotPaths []string
		for _, l := range strings.Split(src.git(args...), "\n") {
			if f := strings.Fields(l); len(f) == 2 {
				wantPaths = append(wantPaths, f[0][:1]+" "+f[1])
			}
		}
		for _, f := range fc.lines["legacy/hum"].sets[i].Files {
			op := map[core.FileOp]string{core.OpAdd: "A", core.OpModify: "M", core.OpChmod: "M", core.OpDelete: "D"}[f.Op]
			if f.OldBlob != nil && f.NewBlob != nil && f.OldMode != f.NewMode && (f.OldMode == core.ModeSymlink || f.NewMode == core.ModeSymlink || f.OldMode == core.ModeGitlink || f.NewMode == core.ModeGitlink) {
				op = "T"
			}
			gotPaths = append(gotPaths, op+" "+strings.TrimPrefix(f.Path, "/hum/"))
		}
		sort.Strings(wantPaths)
		sort.Strings(gotPaths)
		if strings.Join(wantPaths, "|") != strings.Join(gotPaths, "|") {
			t.Fatalf("commit %d diff:\n got  %v\n want %v", i, gotPaths, wantPaths)
		}
	}
	// Author and raw metadata are kept.
	first := fc.lines["legacy/hum"].sets[0]
	if first.By.AuthorEmail != "ada@example.com" || first.Message != "init\n" {
		t.Fatalf("first changeset %+v", first)
	}
	// Snapshot on main equals the head, and anchors the export.
	repo := fc.repos["hum"]
	if repo.CutoverSeq != res.SnapshotSeq || repo.LastExportedSHA == nil || Hex(*repo.LastExportedSHA) != res.SourceHead {
		t.Fatalf("repo after import %+v", repo)
	}
	// Gitlink content is the commit id as hex.
	files, _ := fc.version("legacy/hum@6") // after "add submodule pointer"
	if f, ok := files["/hum/vendor/lib"]; !ok || f.mode != core.ModeGitlink || string(fc.blobs[f.blob]) != strings.Repeat("1", 40) {
		t.Fatal("gitlink content")
	}
}

func TestImportResume(t *testing.T) {
	src := buildSourceRepo(t)
	fc := newFakeCore()
	fc.addRepo("hum")
	fc.failAppendAt = 5
	b := newBridge(t, fc)
	var last ImportProgress
	_, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir, Progress: func(p ImportProgress) { last = p }})
	if err == nil {
		t.Fatal("expected injected failure")
	}
	if last.Done != 4 {
		t.Fatalf("progress before failure %+v", last)
	}
	id := mustSHA(t, last.LastGitSHA)
	res, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir, Resume: &id})
	if err != nil {
		t.Fatal(err)
	}
	chain := strings.Fields(src.git("rev-list", "--first-parent", "--reverse", "main"))
	if len(fc.lines["legacy/hum"].sets) != len(chain) || res.CommitsImported != len(chain)-4 {
		t.Fatalf("after resume: legacy %d, imported %d, chain %d", len(fc.lines["legacy/hum"].sets), res.CommitsImported, len(chain))
	}
}

func TestImportRejects(t *testing.T) {
	fc := newFakeCore()
	fc.addRepo("hum")
	b := newBridge(t, fc)
	for _, u := range []string{"git@github.com:a/b.git", "https://user:pw@example.com/x.git", "ext::sh -c x", "-u", "relative/path", "/a/../b", "http://example.com/x.git"} {
		if _, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: u}); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
	if err := ValidateRemote("git@github.com:a/b.git", true); err != nil {
		t.Errorf("ssh export remote rejected: %v", err)
	}
	if err := ValidateRemote("https://github.com/a/b.git", false); err != nil {
		t.Errorf("https rejected: %v", err)
	}
	if err := ValidateBranch("feat/x"); err != nil {
		t.Error(err)
	}
	for _, br := range []string{"-x", "a..b", "a b", "x.lock"} {
		if ValidateBranch(br) == nil {
			t.Errorf("branch %q accepted", br)
		}
	}
}

func TestImportTreeMismatchStops(t *testing.T) {
	src := buildSourceRepo(t)
	fc := newFakeCore()
	fc.addRepo("hum")
	b := newBridge(t, &corruptingCore{fakeCore: fc})
	_, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	var tm *TreeMismatchError
	if !errors.As(err, &tm) || tm.Where != "core" {
		t.Fatalf("want core tree mismatch, got %v", err)
	}
	if Hex(tm.Commit) != strings.Fields(src.git("rev-list", "--first-parent", "--reverse", "main"))[0] {
		t.Fatalf("mismatch reported on %s", Hex(tm.Commit))
	}
}

// corruptingCore drops the first file of every imported changeset, like a
// core bug would.
type corruptingCore struct{ *fakeCore }

func (c *corruptingCore) AppendImported(ctx context.Context, cl core.Caller, req core.ImportedChangeset) (core.ChangesetRef, error) {
	if len(req.Files) > 0 {
		req.Files = req.Files[1:]
	}
	return c.fakeCore.AppendImported(ctx, cl, req)
}

// A source whose HEAD is detached has no default branch: without a branch the
// import keeps failing as before, with one it imports that branch (12.2).
func TestImportDetachedHeadNeedsBranch(t *testing.T) {
	src := newTestRepo(t)
	src.write("a.txt", "one\n")
	src.commit("one")
	src.write("a.txt", "two\n")
	src.commit("two")
	src.git("checkout", "-q", "-b", "trunk")
	src.write("b.txt", "three\n")
	tip := src.commit("three")
	src.git("checkout", "-q", "--detach", "main")

	fc := newFakeCore()
	fc.addRepo("hum")
	b := newBridge(t, fc)
	_, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	if err == nil || !strings.Contains(err.Error(), "remote has no default branch") {
		t.Fatalf("detached HEAD without a branch: %v", err)
	}
	if l := fc.lines["legacy/hum"]; l != nil && len(l.sets) != 0 {
		t.Fatalf("failed import wrote %d legacy changesets", len(l.sets))
	}

	res, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir, Branch: "trunk"})
	if err != nil {
		t.Fatal(err)
	}
	chain := strings.Fields(src.git("rev-list", "--first-parent", "--reverse", "trunk"))
	if res.CommitsImported != len(chain) || res.SourceHead != chain[len(chain)-1] || res.TreeMismatches != 0 {
		t.Fatalf("result %+v, chain %d", res, len(chain))
	}
	if res.SourceHead != strings.TrimSpace(tip) {
		t.Fatalf("source head %s, trunk tip %s", res.SourceHead, tip)
	}

	if _, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir, Branch: "nope"}); err == nil {
		t.Fatal("import of a missing branch succeeded")
	}
}
