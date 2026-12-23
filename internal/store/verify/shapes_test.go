package verify_test

import (
	"crypto/sha1"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store/verify"
)

// History shapes that must not be reported: each runs every version and the
// full interval checks.

func (e *env) wantCleanEverywhere(ref string) {
	e.t.Helper()
	for _, full := range []bool{false, true} {
		rep := e.run(verify.Options{Ref: ref, Full: full, Versions: -1, Seed: 11})
		wantOK(e.t, rep)
		if tr := rep.Check(verify.CheckTree); tr.Total == 0 || tr.Checked != tr.Total {
			e.t.Fatalf("%s full=%v: tree checked %d of %d", ref, full, tr.Checked, tr.Total)
		}
	}
}

// A file is deleted and a directory of the same name created, then the
// directory goes and the file comes back: paths has two rows (is_dir false
// and true) with one path string. (Core refuses the swap inside a single
// changeset with FILE_DIR_CONFLICT, so it always spans changesets.)
func TestFileDirSwapPasses(t *testing.T) {
	e := newEnv(t)
	e.commit(add("/kb/x", "file x\n"), add("/kb/keep.md", "k\n"))
	e.commit(del("/kb/x", "file x\n"))
	e.commit(add("/kb/x/inner.md", "inner\n"), add("/kb/x/sub/deep.md", "deep\n"))
	e.commit(del("/kb/x/inner.md", "inner\n"), del("/kb/x/sub/deep.md", "deep\n"))
	e.commit(add("/kb/x", "file x again\n"))
	e.wantCleanEverywhere("main")
}

// A rename is a delete plus an add of the same content in one changeset,
// here also across directories (one empties, one is new).
func TestRenamePasses(t *testing.T) {
	e := newEnv(t)
	e.commit(add("/kb/old/a.md", "same\n"), add("/kb/b.md", "b\n"))
	e.commit(del("/kb/old/a.md", "same\n"), add("/kb/new/a.md", "same\n"))
	e.commit(del("/kb/b.md", "b\n"), add("/kb/c.md", "b\n"))
	// and back again
	e.commit(del("/kb/new/a.md", "same\n"), add("/kb/old/a.md", "same\n"))
	e.wantCleanEverywhere("main")
}

func gitSHA(s string) core.SHA1 { return sha1.Sum([]byte(s)) }

// testBlobLevel is the level tests store content at: core keeps only
// level 1 until content is stored per level (#130 K-2).
const testBlobLevel core.Level = 1

// An imported line (refs.kind 3, changesets.kind 3) written through core's
// import interface, then the import snapshot onto main (also kind 3).
func TestImportLinePasses(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "kb"); err != nil {
		t.Fatalf("legacy ref: %v", err)
	}
	blob := func(content string) *core.Hash {
		// Level 1 (internal) is the default level and what the git
		// importer stores at.
		info, err := e.svc.PutBlob(e.ctx, 1, int64(len(content)), strings.NewReader(content))
		if err != nil {
			t.Fatalf("put blob: %v", err)
		}
		return &info.SHA256
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	commit := func(i int, parent string, files ...core.ImportedFile) {
		sha := fmt.Sprintf("c%d", i)
		req := core.ImportedChangeset{Repo: "kb", GitSHA: gitSHA(sha), TreeSHA: gitSHA("tree " + sha),
			AuthorName: "Ann", AuthorEmail: "ann@example.com", AuthorTime: at.Add(time.Duration(i) * time.Hour),
			CommitterName: "Ann", CommitterEmail: "ann@example.com", CommitterTime: at.Add(time.Duration(i) * time.Hour),
			RawMessage: []byte(sha + "\n"), Files: files}
		if parent != "" {
			req.Parents = []core.SHA1{gitSHA(parent)}
		}
		r, err := e.svc.AppendImported(e.ctx, e.admin, req)
		if err != nil {
			t.Fatalf("import %s: %v", sha, err)
		}
		if r.Ref != "legacy/kb" || r.Seq != int64(i) {
			t.Fatalf("import %s: %+v", sha, r)
		}
	}
	commit(1, "",
		core.ImportedFile{Path: "/kb/a.md", Op: core.OpAdd, Blob: blob("a1\n"), Mode: core.ModeFile},
		core.ImportedFile{Path: "/kb/docs/run.sh", Op: core.OpAdd, Blob: blob("run\n"), Mode: core.ModeExec},
		core.ImportedFile{Path: "/kb/docs/deep/c.md", Op: core.OpAdd, Blob: blob("c\n"), Mode: core.ModeFile})
	commit(2, "c1",
		core.ImportedFile{Path: "/kb/a.md", Op: core.OpModify, Blob: blob("a2\n"), Mode: core.ModeFile},
		core.ImportedFile{Path: "/kb/docs/deep/c.md", Op: core.OpDelete},
		core.ImportedFile{Path: "/kb/link", Op: core.OpAdd, Blob: blob("a.md"), Mode: core.ModeSymlink})
	commit(3, "c2",
		core.ImportedFile{Path: "/kb/docs/run.sh", Op: core.OpDelete},
		core.ImportedFile{Path: "/kb/docs/run2.sh", Op: core.OpAdd, Blob: blob("run\n"), Mode: core.ModeExec})

	var kind int16
	if err := e.pool.QueryRow(e.ctx, `SELECT kind FROM refs WHERE name = 'legacy/kb'`).Scan(&kind); err != nil || kind != 3 {
		t.Fatalf("legacy/kb kind %d (%v)", kind, err)
	}
	e.wantCleanEverywhere("legacy/kb")

	if _, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", gitSHA("c3"), core.ImportSource{}); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	var n int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM changesets WHERE ref_id = 1 AND kind = 3`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("main import changesets %d (%v)", n, err)
	}
	e.head = e.commit(modify("/kb/a.md", "a2\n", "a3\n"))
	e.wantCleanEverywhere("main")
	e.wantCleanEverywhere("legacy/kb")
}

// Retention (6.13, v0.2) removes interval rows inside a pruned range and
// reclaims their content. Simulated by hand here: the tree check and the full
// interval checks must not report the missing rows, and the content check
// must not read the reclaimed blob.
func TestPrunedRangeNotReported(t *testing.T) {
	e := newEnv(t)
	seqs := e.history()
	// /kb/docs/b.md: [add, chmod) b1 file, [chmod, modify2) b1 exec,
	// [modify2, now) b2 exec. Prune [add, modify2).
	from, to := seqs["add"], seqs["modify2"]
	var pathID, parentID int64
	var fold string
	if err := e.pool.QueryRow(e.ctx, `SELECT path_id, parent_id, name_fold FROM paths WHERE path = '/kb/docs/b.md' AND NOT is_dir`).
		Scan(&pathID, &parentID, &fold); err != nil {
		t.Fatal(err)
	}
	// Before anything is pruned the history is clean.
	wantOK(t, e.run(verify.Options{Full: true, Versions: -1, Seed: 3}))

	e.exec(`DELETE FROM path_versions WHERE ref_id = 1 AND path_id = $1 AND from_seq >= $2 AND to_seq <= $3`, pathID, from, to)
	// Without a pruned_ranges row this is corruption.
	rep := e.run(verify.Options{Full: true, Versions: -1, Seed: 3, Checks: []string{verify.CheckTree}})
	if rep.OK || len(findProblem(rep, verify.CheckTree, verify.ProblemFileMissing, func(p verify.Problem) bool { return p.Path == "/kb/docs/b.md" })) == 0 ||
		len(findProblem(rep, verify.CheckTree, verify.ProblemChangeNoOpen, nil)) == 0 ||
		len(findProblem(rep, verify.CheckTree, verify.ProblemChangeNoClose, nil)) == 0 {
		t.Fatalf("missing intervals without a pruned range should be reported:\n%s", dump(t, rep))
	}

	e.exec(`INSERT INTO pruned_ranges (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, change_count, first_at, last_at, rule_set_seq, pruned_at)
	  VALUES (1, $1, $2, $3, $4, $5, 2, now(), now(), 1, now())`, pathID, from, to, parentID, fold)
	b1 := h("b1\n")
	e.exec(`UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1`, b1[:])
	if err := os.Remove(e.objectFile("b1\n")); err != nil {
		t.Fatal(err)
	}
	e.wantCleanEverywhere("main")

	// A row left inside the pruned range is still reported.
	e.exec(`INSERT INTO path_versions (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, blob, mode, size)
	  SELECT ref_id, path_id, $2, $3, parent_id, name_fold, $4, mode, 3 FROM path_versions WHERE ref_id = 1 AND path_id = $1 AND to_seq IS NULL`,
		pathID, from, seqs["chmod"], b1[:])
	rep = e.run(verify.Options{Versions: -1, Seed: 3, Checks: []string{verify.CheckTree}})
	if ps := findProblem(rep, verify.CheckTree, verify.ProblemFileExtra, func(p verify.Problem) bool { return p.Path == "/kb/docs/b.md" }); len(ps) == 0 {
		t.Fatalf("a row inside a pruned range should be file_extra:\n%s", dump(t, rep))
	}
}

// A blob reclaimed by retention keeps its blobs row: a path_versions row
// naming it is not blob_not_registered (it is blob_reclaimed, see
// retention_test.go). A blob with no row at all is, also when the lookup is
// split into small batches.
func TestBlobRegistration(t *testing.T) {
	e := newEnv(t)
	e.history()
	a2 := h("a2\n")
	e.exec(`UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1`, a2[:])
	rep := e.run(verify.Options{Versions: -1, Seed: 2, Checks: []string{verify.CheckTree}})
	if ps := findProblem(rep, verify.CheckTree, verify.ProblemBlobUnknown, nil); len(ps) != 0 {
		t.Fatalf("a reclaimed blobs row is still registered:\n%s", dump(t, rep))
	}
	if ps := findProblem(rep, verify.CheckTree, verify.ProblemBlobReclaimed, nil); len(ps) == 0 {
		t.Fatalf("want blob_reclaimed for a live file whose blob is reclaimed:\n%s", dump(t, rep))
	}

	defer verify.SetBatchSize(2)()
	e.exec(`DELETE FROM blobs WHERE sha256 = $1`, a2[:])
	rep = e.run(verify.Options{Seed: 2, Checks: []string{verify.CheckTree}})
	// a2 is live from version 2 on: reported at every rebuilt version >= 2,
	// and nothing else is.
	tr := rep.Check(verify.CheckTree)
	want := 0
	for _, v := range tr.Versions {
		if v >= 2 {
			want++
		}
	}
	ps := findProblem(rep, verify.CheckTree, verify.ProblemBlobUnknown, func(p verify.Problem) bool {
		return p.Path == "/kb/a.md" && p.Blob == blobText("a2\n")
	})
	if want == 0 || len(ps) != want || len(tr.Problems) != want || ps[len(ps)-1].Seq != e.head {
		t.Fatalf("want blob_not_registered for /kb/a.md at %d versions:\n%s", want, dump(t, rep))
	}
}

// Content is read in keyset pages: tiny pages give the same sample, the same
// counts and the same problems as one page.
func TestContentPaging(t *testing.T) {
	e := newEnv(t)
	var ch []core.Change
	for i := 0; i < 23; i++ {
		ch = append(ch, add(fmt.Sprintf("/kb/p/f%02d.txt", i), fmt.Sprintf("page %d\n", i)))
	}
	e.commit(ch...)
	for _, i := range []int{0, 7, 15, 22} {
		if err := os.WriteFile(e.objectFile(fmt.Sprintf("page %d\n", i)), []byte("bad"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runs := func() (sample, full verify.Report) {
		sample = e.run(verify.Options{Ratio: 0.5, Seed: 77, Checks: []string{verify.CheckContent}})
		full = e.run(verify.Options{Full: true, Checks: []string{verify.CheckContent}})
		return
	}
	s1, f1 := runs()
	for _, n := range []int{1, 3, 4} {
		restore := verify.SetBatchSize(n)
		s2, f2 := runs()
		restore()
		for _, pair := range [][2]verify.Report{{s1, s2}, {f1, f2}} {
			a, b := pair[0].Check(verify.CheckContent), pair[1].Check(verify.CheckContent)
			if a.Checked != b.Checked || a.Total != b.Total || !reflect.DeepEqual(a.Problems, b.Problems) {
				t.Fatalf("batch %d differs:\n%s\n%s", n, dump(t, pair[0]), dump(t, pair[1]))
			}
		}
	}
	fc := f1.Check(verify.CheckContent)
	if fc.Checked != fc.Total || len(sampled(fc)) != 4 {
		t.Fatalf("full: %s", dump(t, f1))
	}
	sc := s1.Check(verify.CheckContent)
	if want := (sc.Total + 1) / 2; sc.Checked != want {
		t.Fatalf("sample checked %d, want %d", sc.Checked, want)
	}
}
