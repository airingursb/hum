package gitbridge_test

// Replay test (design 17.1 ⑤) on the real core: import a repo full of edge
// cases into pgcore on PostgreSQL, check every imported version against the
// tree hash of its git commit, then make a change in hum and export it back
// as a fast-forward. The fake-core tests in import_test.go and export_test.go
// cover the bridge logic; this one covers what only the real store can get
// wrong (path intervals, modes, blob storage, the snapshot on main).
//
// 17.1 ⑤ says "import, then export commit by commit and compare". Imported
// history lives on legacy/<repo> and is never exported again (12.2, 12.4),
// so the export side here is the first commit made in hum after the import:
// it must land as a fast-forward on the source head.
//
// Needs HUM_TEST_PG_DSN and a git binary; skipped without either.

import (
	"context"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	gb "github.com/airingursb/hum/internal/gitbridge"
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
	gb.NeedGit(t)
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
func addReplayEdges(t *testing.T, r *gb.TestRepo) {
	t.Helper()
	// octopus: three branches off main, merged in one commit
	base := r.Git("rev-parse", "HEAD")
	for _, b := range []string{"o1", "o2", "o3"} {
		r.Git("checkout", "-q", "-b", b, base)
		r.Write("octo/"+b+".txt", b+"\n")
		r.Commit("octopus " + b)
	}
	r.Git("checkout", "-q", "main")
	gb.GitIn(t, r.Dir(), nil, r.Date(), "merge", "-q", "--no-ff", "-m", "Merge o1 o2 o3", "o1", "o2", "o3")
	if n := len(strings.Fields(r.Git("rev-list", "--parents", "-n", "1", "HEAD"))); n != 5 {
		t.Fatalf("octopus merge has %d parents, want 4", n-1)
	}

	r.Write("crlf.txt", "one\r\ntwo\r\n")
	r.Write("empty.txt", "")
	r.Write("bin/blob.dat", "\x00\x01\x02\xff\xfe\x00tail")
	r.Write("a/b/c/d/e/f/g/h/i/j/k/deep.md", "deep\n")
	r.Write("文档/说明 文件.md", "中文\n")
	r.Commit("content edge cases")

	// rename that only changes case (one commit: the old name goes, the new
	// one comes; never both alive)
	r.Git("mv", "README.md", "Readme.md")
	r.Commit("rename README.md to Readme.md")
}

func TestReplayOnPostgres(t *testing.T) {
	e := newPGEnv(t)
	ctx := context.Background()
	src := gb.BuildSourceRepo(t)
	addReplayEdges(t, src)

	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: "hum"}); err != nil {
		t.Fatal(err)
	}
	b := gb.New(e.svc, gb.Config{WorkDir: t.TempDir(), Committer: gb.Identity{Name: "hum", Email: "hum@noreply.example.com"}})
	res, err := b.Import(ctx, e.admin, gb.ImportRequest{Repo: "hum", RemoteURL: src.Dir()})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	chain := strings.Fields(src.Git("rev-list", "--first-parent", "--reverse", "main"))
	// Side commits: side 1, side 2, other root, o1, o2, o3.
	if res.CommitsImported != len(chain) || res.TreeMismatches != 0 || res.NotRebuildable != 0 ||
		res.SideCommitsMapped != 6 || res.LegacyHeadSeq != int64(len(chain)) || res.SourceHead != chain[len(chain)-1] {
		t.Fatalf("import result %+v, chain %d", res, len(chain))
	}

	// Every legacy version has the tree of its commit.
	for i, sha := range chain {
		want := src.Git("rev-parse", sha+"^{tree}")
		tr, _, err := gb.CoreTree(ctx, e.svc, e.admin, "legacy/hum@"+strconv.Itoa(i+1), "/hum/", nil)
		if err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
		if got, _ := tr.Hash(); gb.Hex(got) != want {
			t.Fatalf("commit %d %s (%s): tree %s want %s", i, sha[:7], src.Git("log", "-1", "--format=%s", sha), gb.Hex(got), want)
		}
	}
	// The snapshot on main is the source head.
	tr, _, err := gb.CoreTree(ctx, e.svc, e.admin, "main", "/hum/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := tr.Hash(); gb.Hex(got) != src.Git("rev-parse", "main^{tree}") {
		t.Fatalf("main tree %s, source head tree %s", gb.Hex(got), src.Git("rev-parse", "main^{tree}"))
	}
	// Every file on main reads back with the content its hash names, so the
	// objects themselves are checked, not only the interval rows.
	_, files, err := gb.CoreTree(ctx, e.svc, e.admin, "main", "/hum/", nil)
	if err != nil || len(files) == 0 {
		t.Fatalf("main files: %d, %v", len(files), err)
	}
	for rel, h := range files {
		p := "/hum/" + strings.TrimPrefix(rel, "/")
		r, err := e.svc.ReadFiles(ctx, e.admin, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: p}}})
		if err != nil || len(r.Files) != 1 || !r.Files[0].Exists {
			t.Fatalf("read %s: %v %+v", p, err, r.Files)
		}
		if got := core.Hash(sha256.Sum256(r.Files[0].Content)); got != h {
			t.Fatalf("read %s: content hash %x, tree says %x", p, got[:4], h[:4])
		}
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
	gb.GitIn(t, filepath.Dir(bare), nil, "", "clone", "-q", "--bare", src.Dir(), bare)
	head := gb.GitIn(t, bare, nil, "", "rev-parse", "main")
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
	ex, err := b.Export(ctx, e.admin, gb.ExportRequest{Repo: "hum", Push: true, Remote: bare})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if ex.CommitsWritten != 1 || !ex.Pushed {
		t.Fatalf("export result %+v", ex)
	}
	if p := gb.GitIn(t, bare, nil, "", "rev-parse", "main^"); p != head {
		t.Fatalf("exported commit's parent %s, want source head %s", p, head)
	}
	want := gb.GitIn(t, bare, nil, "", "ls-tree", "-r", head)
	added := "100644 blob " + gb.Hex(gb.HashObject("blob", []byte("written in hum\n"))) + "\tdocs/note.md"
	var rest []string
	found := false
	for _, l := range strings.Split(gb.GitIn(t, bare, nil, "", "ls-tree", "-r", "main"), "\n") {
		if l == added {
			found = true
			continue
		}
		rest = append(rest, l)
	}
	if !found || strings.Join(rest, "\n") != want {
		t.Fatalf("exported tree, minus %q:\n%s\nsource head:\n%s", added, strings.Join(rest, "\n"), want)
	}
	gb.GitIn(t, bare, nil, "", "fsck", "--no-dangling")
}

// Two names in one directory that differ only by case cannot both live in
// hum (6.2); importing such a commit stops with CASE_COLLISION (12.2 table).
func TestReplayCaseCollisionStops(t *testing.T) {
	e := newPGEnv(t)
	ctx := context.Background()
	src := gb.NewTestRepo(t)
	src.Write("docs/readme.md", "lower\n")
	src.Commit("init")
	src.Write("docs/README.md", "upper\n")
	second := src.Commit("add README.md next to readme.md")
	if n := len(strings.Fields(src.Git("ls-tree", "--name-only", "HEAD", "docs/"))); n != 2 {
		t.Skipf("source repo has %d names in docs/, want 2 (case-insensitive file system)", n)
	}

	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: "hum"}); err != nil {
		t.Fatal(err)
	}
	b := gb.New(e.svc, gb.Config{WorkDir: t.TempDir(), Committer: gb.Identity{Name: "hum", Email: "hum@noreply.example.com"}})
	_, err := b.Import(ctx, e.admin, gb.ImportRequest{Repo: "hum", RemoteURL: src.Dir()})
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.CaseCollision {
		t.Fatalf("import err %v, want %s", err, apierr.CaseCollision)
	}
	if !strings.Contains(ce.Message, second) {
		t.Fatalf("CASE_COLLISION %q does not name the commit %s", ce.Message, second)
	}
	// It stopped after the first commit: legacy has version 1 only, and no
	// snapshot reached main.
	if _, _, err := gb.CoreTree(ctx, e.svc, e.admin, "legacy/hum@1", "/hum/", nil); err != nil {
		t.Fatalf("legacy/hum@1: %v", err)
	}
	if _, err := e.svc.ReadFiles(ctx, e.admin, core.ReadFilesRequest{Version: "legacy/hum@2", Files: []core.FileReadSpec{{Path: "/hum/docs/readme.md"}}}); err == nil {
		t.Fatal("legacy/hum@2 exists after the import stopped")
	}
	if _, files, err := gb.CoreTree(ctx, e.svc, e.admin, "main", "/hum/", nil); err == nil && len(files) != 0 {
		t.Fatalf("main has %d files under /hum/ after a stopped import", len(files))
	}
}
