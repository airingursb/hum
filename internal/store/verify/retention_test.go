package verify_test

import (
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store/verify"
)

// The retention invariants (6.13): path_versions and pruned_ranges do not
// overlap, pruned_ranges rows are well formed, and no path_versions row
// names content that is reclaimed at every level. Retention itself is v0.2;
// its effect is simulated by hand like in TestPrunedRangeNotReported.

// fileRow returns path_id, parent_id and name_fold of a file.
func (e *env) fileRow(p string) (id, parent int64, fold string) {
	e.t.Helper()
	if err := e.pool.QueryRow(e.ctx, `SELECT path_id, parent_id, name_fold FROM paths WHERE path = $1 AND NOT is_dir`, p).
		Scan(&id, &parent, &fold); err != nil {
		e.t.Fatalf("path %s: %v", p, err)
	}
	return
}

// prune does what the prune job does to a file of main: removes its closed
// intervals inside [from, to) and records the range with changes changes.
func (e *env) prune(p string, from, to int64, changes int) {
	e.t.Helper()
	id, _, _ := e.fileRow(p)
	e.exec(`DELETE FROM path_versions WHERE ref_id = 1 AND path_id = $1 AND from_seq >= $2 AND to_seq <= $3`, id, from, to)
	e.addRange(p, from, to, changes)
}

// addRange inserts a pruned_ranges row for a file of main, nothing else.
func (e *env) addRange(p string, from, to int64, changes int) {
	e.t.Helper()
	id, parent, fold := e.fileRow(p)
	e.exec(`INSERT INTO pruned_ranges (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, change_count, first_at, last_at, rule_set_seq, pruned_at)
	  VALUES (1, $1, $2, $3, $4, $5, $6, now(), now(), 1, now())`, id, from, to, parent, fold, changes)
}

func (e *env) reclaim(content string) {
	e.t.Helper()
	b := h(content)
	e.exec(`UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1`, b[:])
}

// fullTree runs the tree check with Full (and every version rebuilt).
func (e *env) fullTree() verify.Report {
	e.t.Helper()
	return e.run(verify.Options{Full: true, Versions: -1, Seed: 5, Checks: []string{verify.CheckTree}})
}

// wantProblem fails unless rep has a tree problem of kind on line chain at
// seq for path; it returns the first one.
func wantProblem(t *testing.T, rep verify.Report, kind, chain string, seq int64, path string) verify.Problem {
	t.Helper()
	ps := findProblem(rep, verify.CheckTree, kind, func(p verify.Problem) bool {
		return p.Chain == chain && p.Seq == seq && p.Path == path
	})
	if len(ps) == 0 || rep.OK {
		t.Fatalf("want %s %s@%d %s:\n%s", kind, chain, seq, path, dump(t, rep))
	}
	return ps[0]
}

func noProblem(t *testing.T, rep verify.Report, kinds ...string) {
	t.Helper()
	for _, k := range kinds {
		if ps := findProblem(rep, verify.CheckTree, k, nil); len(ps) != 0 {
			t.Fatalf("unexpected %s:\n%s", k, dump(t, rep))
		}
	}
}

// Well-formed prunes pass every check in both modes: one range on
// /kb/docs/b.md split in two adjacent rows (to_seq of one = from_seq of the
// next), one on /kb/docs/deep/c.md ending at its delete (a delete at to_seq
// is outside the range). The reclaimed b1 and c1 are no longer named by any
// path_versions row and are not reported (regression: a reclaimed blob with
// no reference is fine).
func TestRetentionWellFormedPasses(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	e.prune("/kb/docs/b.md", s["add"], s["modify2"], 0) // rows below replace this one
	bID, _, _ := e.fileRow("/kb/docs/b.md")
	e.exec(`DELETE FROM pruned_ranges WHERE path_id = $1`, bID)
	e.addRange("/kb/docs/b.md", s["add"], s["chmod"], 1)
	e.addRange("/kb/docs/b.md", s["chmod"], s["modify2"], 1)
	e.prune("/kb/docs/deep/c.md", s["add"], s["delete"], 1)
	e.reclaim("b1\n")
	e.reclaim("c1\n")
	e.wantCleanEverywhere("main")
}

// 1. A path_versions row inside a pruned range: left behind (closed), or the
// live interval of a range that runs past its start.
func TestIntervalInPrunedRange(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	e.prune("/kb/docs/b.md", s["add"], s["modify2"], 2)
	wantOK(t, e.fullTree())

	// A closed interval left in the range, naming live content (b2) so that
	// only the overlap is wrong with it.
	b2 := h("b2\n")
	bID, _, _ := e.fileRow("/kb/docs/b.md")
	e.exec(`INSERT INTO path_versions (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, blob, mode, size)
	  SELECT ref_id, path_id, $2, $3, parent_id, name_fold, $4, mode, 3 FROM path_versions WHERE ref_id = 1 AND path_id = $1 AND to_seq IS NULL`,
		bID, s["modify"], s["chmod"], b2[:])
	rep := e.fullTree()
	p := wantProblem(t, rep, verify.ProblemInPrunedRange, "main", s["modify"], "/kb/docs/b.md")
	if !strings.Contains(p.Detail, "overlaps pruned range") {
		t.Fatalf("detail %q", p.Detail)
	}
	// Not a whole-table check in sample mode.
	rep = e.run(verify.Options{Seed: 5, Checks: []string{verify.CheckTree}})
	noProblem(t, rep, verify.ProblemInPrunedRange)
	e.exec(`DELETE FROM path_versions WHERE path_id = $1 AND from_seq = $2`, bID, s["modify"])

	// The live interval [modify2, now) of a range that runs one past it.
	e.exec(`UPDATE pruned_ranges SET to_seq = to_seq + 1 WHERE path_id = $1`, bID)
	wantProblem(t, e.fullTree(), verify.ProblemInPrunedRange, "main", s["modify2"], "/kb/docs/b.md")
}

// 2a. from_seq >= to_seq.
func TestBadPrunedRange(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	e.addRange("/kb/a.md", s["readd"], s["readd"], 0)
	p := wantProblem(t, e.fullTree(), verify.ProblemBadPrunedRange, "main", s["readd"], "/kb/a.md")
	if !strings.Contains(p.Detail, "from_seq >= to_seq") {
		t.Fatalf("detail %q", p.Detail)
	}
	e.exec(`UPDATE pruned_ranges SET to_seq = from_seq - 1`)
	wantProblem(t, e.fullTree(), verify.ProblemBadPrunedRange, "main", s["readd"], "/kb/a.md")
}

// 2b. Two ranges of one file overlap.
func TestPrunedRangeOverlap(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	e.prune("/kb/docs/b.md", s["add"], s["modify2"], 2)
	e.addRange("/kb/docs/b.md", s["chmod"], s["modify2"], 1)
	rep := e.fullTree()
	p := wantProblem(t, rep, verify.ProblemPrunedOverlap, "main", s["chmod"], "/kb/docs/b.md")
	if !strings.Contains(p.Detail, "previous range") {
		t.Fatalf("detail %q", p.Detail)
	}
	if n := len(findProblem(rep, verify.CheckTree, verify.ProblemPrunedOverlap, nil)); n != 1 {
		t.Fatalf("want one overlap, got %d:\n%s", n, dump(t, rep))
	}
}

// 2c. change_count differs from the changes of the file in the range.
func TestPrunedChangeCount(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	e.prune("/kb/docs/b.md", s["add"], s["modify2"], 3)
	rep := e.fullTree()
	p := wantProblem(t, rep, verify.ProblemPrunedCount, "main", s["add"], "/kb/docs/b.md")
	if !strings.Contains(p.Detail, "change_count 3, change log 2") {
		t.Fatalf("detail %q", p.Detail)
	}
	noProblem(t, rep, verify.ProblemInPrunedRange, verify.ProblemBadPrunedRange, verify.ProblemPrunedOverlap, verify.ProblemPrunedDelete)
}

// 2d. A delete inside the range (the delete at to_seq is fine, see
// TestRetentionWellFormedPasses).
func TestPrunedRangeHasDelete(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	// c.md: added at add, deleted at delete; the range runs on to readd.
	// change_count 2 matches the change log (add + delete) so only the
	// delete is wrong.
	e.prune("/kb/docs/deep/c.md", s["add"], s["readd"], 2)
	rep := e.fullTree()
	p := wantProblem(t, rep, verify.ProblemPrunedDelete, "main", s["delete"], "/kb/docs/deep/c.md")
	if !strings.Contains(p.Detail, "delete at") {
		t.Fatalf("detail %q", p.Detail)
	}
	noProblem(t, rep, verify.ProblemPrunedCount)
}

// 3. Content named by a path_versions row is reclaimed at every level: the
// live a2 (reported at every rebuilt version too) and the closed a1. A
// second, unreclaimed level of a2 makes a2 fine again.
func TestBlobReclaimedReported(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	e.reclaim("a2\n")
	e.reclaim("a1\n")

	rep := e.fullTree()
	p := wantProblem(t, rep, verify.ProblemBlobReclaimed, "main", s["modify"], "/kb/a.md")
	if p.Blob != blobText("a2\n") {
		t.Fatalf("blob %s:\n%s", p.Blob, dump(t, rep))
	}
	if p := wantProblem(t, rep, verify.ProblemBlobReclaimed, "main", s["add"], "/kb/a.md"); p.Blob != blobText("a1\n") {
		t.Fatalf("blob %s:\n%s", p.Blob, dump(t, rep))
	}
	noProblem(t, rep, verify.ProblemBlobUnknown)

	// Sample mode: at the rebuilt versions only (the head shows a2).
	rep = e.run(verify.Options{Seed: 5, Checks: []string{verify.CheckTree}})
	wantProblem(t, rep, verify.ProblemBlobReclaimed, "", e.head, "/kb/a.md")

	// a1 and a2 get a level-0 row that is not reclaimed.
	for _, c := range []string{"a1\n", "a2\n"} {
		b := h(c)
		e.exec(`INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
		  SELECT sha256, 0, size, stored_size, compression, git_sha1, is_text, now() FROM blobs WHERE sha256 = $1`, b[:])
	}
	wantOK(t, e.fullTree())
	wantOK(t, e.run(verify.Options{Seed: 5, Checks: []string{verify.CheckTree}}))
}

// 3, any line: content reclaimed under another line than Options.Ref is
// reported by Full with that line's name.
func TestBlobReclaimedOtherLine(t *testing.T) {
	e := newEnv(t)
	e.history()
	if _, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "kb"); err != nil {
		t.Fatalf("legacy ref: %v", err)
	}
	const content = "only on legacy\n"
	info, err := e.svc.PutBlob(e.ctx, int64(len(content)), strings.NewReader(content))
	if err != nil {
		t.Fatalf("put blob: %v", err)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := e.svc.AppendImported(e.ctx, e.admin, core.ImportedChangeset{Repo: "kb", GitSHA: gitSHA("l1"), TreeSHA: gitSHA("tree l1"),
		AuthorName: "Ann", AuthorEmail: "ann@example.com", AuthorTime: at, CommitterName: "Ann", CommitterEmail: "ann@example.com",
		CommitterTime: at, RawMessage: []byte("l1\n"),
		Files: []core.ImportedFile{{Path: "/kb/old.md", Op: core.OpAdd, Blob: &info.SHA256, Mode: core.ModeFile}}}); err != nil {
		t.Fatalf("import: %v", err)
	}
	wantOK(t, e.fullTree())

	e.reclaim(content)
	rep := e.fullTree() // Ref main
	if p := wantProblem(t, rep, verify.ProblemBlobReclaimed, "legacy/kb", 1, "/kb/old.md"); p.Blob != blobText(content) {
		t.Fatalf("blob %s", p.Blob)
	}
	if !strings.Contains(rep.Summary, "blob_reclaimed legacy/kb@1 /kb/old.md") {
		t.Fatalf("summary %q", rep.Summary)
	}
	// Sample mode on main does not look at the other line.
	wantOK(t, e.run(verify.Options{Seed: 5, Versions: -1, Checks: []string{verify.CheckTree}}))
}

// The retention problems are capped by MaxProblems like the others.
func TestRetentionProblemsTruncated(t *testing.T) {
	e := newEnv(t)
	e.history()
	for _, c := range []string{"a1\n", "a2\n", "b1\n", "b2\n", "c1\n"} {
		e.reclaim(c)
	}
	rep := e.run(verify.Options{Full: true, Versions: 1, Seed: 5, MaxProblems: 2, Checks: []string{verify.CheckTree}})
	tr := rep.Check(verify.CheckTree)
	if tr.Status != verify.StatusFailed || len(tr.Problems) != 2 || tr.Truncated == 0 {
		t.Fatalf("want 2 problems and some truncated:\n%s", dump(t, rep))
	}
}
