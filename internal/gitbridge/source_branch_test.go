package gitbridge

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// Issue #104: import records the source remote and branch in repos, export
// pushes back to that branch instead of a guessed "main".

// sourceOn builds a small source repo whose first branch is initial, and
// returns a bare clone of it (the "remote" for import and export).
func sourceOn(t *testing.T, initial string) (work *testRepo, bare string) {
	t.Helper()
	needGit(t)
	r := &testRepo{t: t, dir: t.TempDir(), tick: 1700000000}
	gitIn(t, r.dir, nil, "", "init", "-q", "-b", initial)
	r.write("README.md", "hello\n")
	r.commit("init")
	r.write("docs/a.md", "a\n")
	r.commit("docs: add a")
	bare = filepath.Join(t.TempDir(), "src.git")
	gitIn(t, filepath.Dir(bare), nil, "", "clone", "-q", "--bare", r.dir, bare)
	return r, bare
}

// hasRef reports whether a ref exists in a repo.
func hasRef(t *testing.T, dir, ref string) bool {
	t.Helper()
	out := gitIn(t, dir, nil, "", "for-each-ref", "--format=%(refname)", ref)
	return out == ref
}

// ① Source default branch is master: import records it, export lands on
// refs/heads/master and does not need (or create) main.
func TestImportRecordsMasterAndExportPushesThere(t *testing.T) {
	_, bare := sourceOn(t, "master")
	oldHead := gitIn(t, bare, nil, "", "rev-parse", "refs/heads/master")

	fc := newFakeCore()
	r := fc.addRepo("hum")
	b := newBridge(t, fc)
	if _, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: "file://" + bare}); err != nil {
		t.Fatal(err)
	}
	if r.DefaultBranch != "master" {
		t.Fatalf("default_branch = %q, want master", r.DefaultBranch)
	}
	if r.RemoteURL != bare {
		t.Fatalf("remote_url = %q, want the normalized path %q", r.RemoteURL, bare)
	}

	r.ExportRemote = bare
	fc.commitMain("feat: change made in hum", agent(), t0, map[string]*string{"/hum/docs/new.md": ptr("new\n")})
	res, err := b.Export(context.Background(), admin, ExportRequest{Repo: "hum", Push: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.CommitsWritten != 1 || !res.Pushed {
		t.Fatalf("result %+v", res)
	}
	if p := gitIn(t, bare, nil, "", "rev-parse", "refs/heads/master^"); p != oldHead {
		t.Fatalf("exported commit's parent %s, want source head %s", p, oldHead)
	}
	if res.Head == "" || gitIn(t, bare, nil, "", "rev-parse", "refs/heads/master") != res.Head {
		t.Fatalf("master is not at the exported head %v", res.Head)
	}
	if hasRef(t, bare, "refs/heads/main") {
		t.Fatal("export created refs/heads/main")
	}
	gitIn(t, bare, nil, "", "fsck", "--no-dangling")
}

// ② Import of an explicit branch while the remote also has main: export goes
// to that branch, main is left alone.
func TestImportBranchExportPushesBackToIt(t *testing.T) {
	src, bare := sourceOn(t, "main")
	src.git("checkout", "-q", "-b", "feature")
	src.write("feature.txt", "f\n")
	src.commit("feat: on feature")
	gitIn(t, bare, nil, "", "fetch", "-q", src.dir, "+refs/heads/feature:refs/heads/feature")
	mainHead := gitIn(t, bare, nil, "", "rev-parse", "refs/heads/main")
	featureHead := gitIn(t, bare, nil, "", "rev-parse", "refs/heads/feature")
	if gitIn(t, bare, nil, "", "symbolic-ref", "HEAD") != "refs/heads/main" {
		t.Fatal("setup: remote HEAD should be main")
	}

	fc := newFakeCore()
	r := fc.addRepo("hum")
	b := newBridge(t, fc)
	res, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: bare, Branch: "feature"})
	if err != nil {
		t.Fatal(err)
	}
	if res.SourceHead != featureHead {
		t.Fatalf("imported head %s, want feature %s", res.SourceHead, featureHead)
	}
	if r.DefaultBranch != "feature" || r.RemoteURL != bare {
		t.Fatalf("recorded source %q %q, want %q feature", r.RemoteURL, r.DefaultBranch, bare)
	}

	r.ExportRemote = bare
	fc.commitMain("feat: change made in hum", agent(), t0, map[string]*string{"/hum/docs/new.md": ptr("new\n")})
	ex, err := b.Export(context.Background(), admin, ExportRequest{Repo: "hum", Push: true})
	if err != nil {
		t.Fatal(err)
	}
	if ex.CommitsWritten != 1 || !ex.Pushed {
		t.Fatalf("result %+v", ex)
	}
	if p := gitIn(t, bare, nil, "", "rev-parse", "refs/heads/feature^"); p != featureHead {
		t.Fatalf("feature's new parent %s, want %s", p, featureHead)
	}
	if h := gitIn(t, bare, nil, "", "rev-parse", "refs/heads/main"); h != mainHead {
		t.Fatalf("main moved to %s (was %s)", h, mainHead)
	}
}

// ③ Regression: repos imported before #104 have default_branch empty; export
// still pushes to main, as before.
func TestExportWithoutRecordedBranchStillUsesMain(t *testing.T) {
	_, bare := sourceOn(t, "main")
	oldHead := gitIn(t, bare, nil, "", "rev-parse", "refs/heads/main")

	fc := newFakeCore()
	r := fc.addRepo("hum")
	b := newBridge(t, fc)
	if _, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: bare}); err != nil {
		t.Fatal(err)
	}
	// Old data: nothing was recorded.
	r.DefaultBranch, r.RemoteURL = "", ""

	r.ExportRemote = bare
	fc.commitMain("feat: change made in hum", agent(), t0, map[string]*string{"/hum/docs/new.md": ptr("new\n")})
	ex, err := b.Export(context.Background(), admin, ExportRequest{Repo: "hum", Push: true})
	if err != nil {
		t.Fatal(err)
	}
	if ex.CommitsWritten != 1 || !ex.Pushed {
		t.Fatalf("result %+v", ex)
	}
	if p := gitIn(t, bare, nil, "", "rev-parse", "refs/heads/main^"); p != oldHead {
		t.Fatalf("main's new parent %s, want %s", p, oldHead)
	}

	// And an old master-only import still fails the way it did (no silent
	// push elsewhere): the fallback is main, which the remote lacks.
	_, mbare := sourceOn(t, "master")
	fc2 := newFakeCore()
	r2 := fc2.addRepo("hum")
	b2 := newBridge(t, fc2)
	if _, err := b2.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: mbare}); err != nil {
		t.Fatal(err)
	}
	r2.DefaultBranch = ""
	r2.ExportRemote = mbare
	fc2.commitMain("feat: change made in hum", agent(), t0, map[string]*string{"/hum/docs/new.md": ptr("new\n")})
	_, err = b2.Export(context.Background(), admin, ExportRequest{Repo: "hum", Push: true})
	if !errors.Is(err, ErrRemoteMoved) || !strings.Contains(err.Error(), "branch main is missing") {
		t.Fatalf("want missing-main ErrRemoteMoved, got %v", err)
	}
}

// The importer hands the branch it actually fetched to core, not the request
// field: with Branch empty it is the remote's HEAD branch.
func TestImportPassesResolvedSource(t *testing.T) {
	_, bare := sourceOn(t, "trunk")
	rec := &sourceRecorder{fakeCore: newFakeCore()}
	rec.addRepo("hum")
	b := newBridge(t, rec)
	if _, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: "file://" + bare}); err != nil {
		t.Fatal(err)
	}
	want := []core.ImportSource{{RemoteURL: bare, SourceBranch: "trunk"}}
	if len(rec.got) != 1 || rec.got[0] != want[0] {
		t.Fatalf("SnapshotToMain got sources %+v, want %+v", rec.got, want)
	}
}

type sourceRecorder struct {
	*fakeCore
	got []core.ImportSource
}

func (s *sourceRecorder) SnapshotToMain(ctx context.Context, c core.Caller, repo string, head core.SHA1, src ...core.ImportSource) (core.ChangesetRef, error) {
	s.got = append(s.got, src...)
	return s.fakeCore.SnapshotToMain(ctx, c, repo, head, src...)
}
