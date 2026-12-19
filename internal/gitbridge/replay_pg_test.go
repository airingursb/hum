package gitbridge

// Replay test (design 17.1 ⑤) on the real core: import a repo full of edge
// cases into pgcore on PostgreSQL, check every imported version against the
// tree hash of its git commit, then make a change in hum and export it back
// as a fast-forward. The fake-core tests in import_test.go and export_test.go
// cover the bridge logic; this one covers what only the real store can get
// wrong (path intervals, modes, blob storage, the snapshot on main).
//
// Needs HUM_TEST_PG_DSN and a git binary; skipped without either.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

type pgEnv struct {
	svc   *pgcore.Service
	admin core.Caller
}

func newPGEnv(t *testing.T) *pgEnv {
	t.Helper()
	needGit(t)
	db := pgtest.New(t)
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := pgcore.New(pgcore.Config{Pool: db.Pool, Objects: objects, Merger: merge.Merger{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	issued, err := svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	admin, err := svc.Authenticate(ctx, issued.Secret)
	if err != nil {
		t.Fatal(err)
	}
	return &pgEnv{svc: svc, admin: admin}
}

// addReplayEdges extends buildSourceRepo with cases it does not have: an
// octopus merge (four parents), a rename that only changes case, CRLF and
// binary content, an empty file, a deep path and a non-ASCII name with a
// space.
func addReplayEdges(t *testing.T, r *testRepo) {
	t.Helper()
	// octopus: three branches off main, merged in one commit
	base := r.git("rev-parse", "HEAD")
	for _, b := range []string{"o1", "o2", "o3"} {
		r.git("checkout", "-q", "-b", b, base)
		r.write("octo/"+b+".txt", b+"\n")
		r.commit("octopus " + b)
	}
	r.git("checkout", "-q", "main")
	gitIn(t, r.dir, nil, r.date(), "merge", "-q", "--no-ff", "-m", "Merge o1 o2 o3", "o1", "o2", "o3")
	if n := len(strings.Fields(r.git("rev-list", "--parents", "-n", "1", "HEAD"))); n != 5 {
		t.Fatalf("octopus merge has %d parents, want 4", n-1)
	}

	r.write("crlf.txt", "one\r\ntwo\r\n")
	r.write("empty.txt", "")
	r.write("bin/blob.dat", "\x00\x01\x02\xff\xfe\x00tail")
	r.write("a/b/c/d/e/f/g/h/i/j/k/deep.md", "deep\n")
	r.write("文档/说明 文件.md", "中文\n")
	r.commit("content edge cases")

	// rename that only changes case (one commit: the old name goes, the new
	// one comes; never both alive)
	r.git("mv", "README.md", "Readme.md")
	r.commit("rename README.md to Readme.md")
}

func TestReplayOnPostgres(t *testing.T) {
	e := newPGEnv(t)
	ctx := context.Background()
	src := buildSourceRepo(t)
	addReplayEdges(t, src)

	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: "hum"}); err != nil {
		t.Fatal(err)
	}
	b := New(e.svc, Config{WorkDir: t.TempDir(), Committer: Identity{Name: "hum", Email: "hum@noreply.example.com"}})
	res, err := b.Import(ctx, e.admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	chain := strings.Fields(src.git("rev-list", "--first-parent", "--reverse", "main"))
	if res.CommitsImported != len(chain) || res.TreeMismatches != 0 || res.SourceHead != chain[len(chain)-1] {
		t.Fatalf("import result %+v, chain %d", res, len(chain))
	}

	// Every legacy version has the tree of its commit.
	for i, sha := range chain {
		want := src.git("rev-parse", sha+"^{tree}")
		tr, _, err := coreTree(ctx, e.svc, e.admin, "legacy/hum@"+strconv.Itoa(i+1), "/hum/", nil)
		if err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
		if got, _ := tr.Hash(); Hex(got) != want {
			t.Fatalf("commit %d %s (%s): tree %s want %s", i, sha[:7], src.git("log", "-1", "--format=%s", sha), Hex(got), want)
		}
	}
	// The snapshot on main is the source head.
	tr, _, err := coreTree(ctx, e.svc, e.admin, "main", "/hum/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := tr.Hash(); Hex(got) != src.git("rev-parse", "main^{tree}") {
		t.Fatalf("main tree %s, source head tree %s", Hex(got), src.git("rev-parse", "main^{tree}"))
	}
	// Byte-exact content for the cases text handling could damage.
	for path, want := range map[string]string{
		"/hum/crlf.txt":     "one\r\ntwo\r\n",
		"/hum/empty.txt":    "",
		"/hum/bin/blob.dat": "\x00\x01\x02\xff\xfe\x00tail",
	} {
		r, err := e.svc.ReadFiles(ctx, e.admin, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: path}}})
		if err != nil || len(r.Files) != 1 || !r.Files[0].Exists || string(r.Files[0].Content) != want {
			t.Fatalf("read %s: %v %+v", path, err, r.Files)
		}
	}

	// A change made in hum exports as one commit on top of the source head.
	bare := filepath.Join(t.TempDir(), "src.git")
	gitIn(t, filepath.Dir(bare), nil, "", "clone", "-q", "--bare", src.dir, bare)
	head := gitIn(t, bare, nil, "", "rev-parse", "main")
	d, err := e.svc.OpenDraft(ctx, e.admin, core.OpenDraftRequest{Title: "docs: add a note", Paths: []string{"/hum/docs/"}})
	if err != nil {
		t.Fatal(err)
	}
	w, err := e.svc.WriteChanges(ctx, e.admin, core.WriteChangesRequest{DraftID: d.Draft.ID,
		Changes: []core.Change{{Path: "/hum/docs/note.md", Op: core.OpAdd, Content: []byte("written in hum\n")}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Merge(ctx, e.admin, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev}); err != nil {
		t.Fatal(err)
	}
	ex, err := b.Export(ctx, e.admin, ExportRequest{Repo: "hum", Push: true, Remote: bare})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if ex.CommitsWritten != 1 || !ex.Pushed {
		t.Fatalf("export result %+v", ex)
	}
	if p := gitIn(t, bare, nil, "", "rev-parse", "main^"); p != head {
		t.Fatalf("exported commit's parent %s, want source head %s", p, head)
	}
	want := gitIn(t, bare, nil, "", "ls-tree", "-r", head)
	got := gitIn(t, bare, nil, "", "ls-tree", "-r", "main")
	added := "100644 blob " + Hex(HashObject("blob", []byte("written in hum\n"))) + "\tdocs/note.md\n"
	if !strings.Contains(got, added) || strings.Replace(got, added, "", 1) != want {
		t.Fatalf("exported tree:\n%s\nsource head:\n%s", got, want)
	}
	gitIn(t, bare, nil, "", "fsck", "--no-dangling")
}

// Two names in one directory that differ only by case cannot both live in
// hum (6.2); importing such a commit stops with CASE_COLLISION (12.2 table).
func TestReplayCaseCollisionStops(t *testing.T) {
	e := newPGEnv(t)
	ctx := context.Background()
	src := newTestRepo(t)
	src.write("docs/readme.md", "lower\n")
	src.commit("init")
	src.write("docs/README.md", "upper\n")
	src.commit("add README.md next to readme.md")
	if _, err := os.Stat(filepath.Join(src.dir, "docs/README.md")); err != nil {
		t.Skipf("file system folds case, cannot build the source repo: %v", err)
	}
	if n := len(strings.Fields(src.git("ls-tree", "--name-only", "HEAD", "docs/"))); n != 2 {
		t.Skipf("source repo has %d names in docs/, want 2 (case-insensitive file system)", n)
	}

	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: "hum"}); err != nil {
		t.Fatal(err)
	}
	b := New(e.svc, Config{WorkDir: t.TempDir(), Committer: Identity{Name: "hum", Email: "hum@noreply.example.com"}})
	_, err := b.Import(ctx, e.admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.CaseCollision {
		t.Fatalf("import err %v, want %s", err, apierr.CaseCollision)
	}
}
