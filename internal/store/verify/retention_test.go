package verify_test

import (
	"fmt"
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
	e.addRangeOn(1, p, from, to, changes)
}

// addRangeOn is addRange on the line ref.
func (e *env) addRangeOn(ref int16, p string, from, to int64, changes int) {
	e.t.Helper()
	id, parent, fold := e.fileRow(p)
	e.exec(`INSERT INTO pruned_ranges (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, change_count, first_at, last_at, rule_set_seq, pruned_at)
	  VALUES ($1, $2, $3, $4, $5, $6, $7, now(), now(), 1, now())`, ref, id, from, to, parent, fold, changes)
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
// is outside the range). Each keeps the file's latest version: b.md's live
// [modify2, now), and c.md's [readd2, now) after it comes back (without
// that, its pruned [add, delete) would be its latest version). The
// reclaimed b1 and c1 are no longer named by any path_versions row and are
// not reported (regression: a reclaimed blob with no reference is fine).
func TestRetentionWellFormedPasses(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	readd2 := e.commit(add("/kb/docs/deep/c.md", "c2\n"))
	e.prune("/kb/docs/b.md", s["add"], s["modify2"], 0) // rows below replace this one
	bID, _, _ := e.fileRow("/kb/docs/b.md")
	e.exec(`DELETE FROM pruned_ranges WHERE path_id = $1`, bID)
	e.addRange("/kb/docs/b.md", s["add"], s["chmod"], 1)
	e.addRange("/kb/docs/b.md", s["chmod"], s["modify2"], 1)
	e.prune("/kb/docs/deep/c.md", s["add"], s["delete"], 1)
	cID, _, _ := e.fileRow("/kb/docs/deep/c.md")
	var n int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM path_versions
	  WHERE ref_id = 1 AND path_id = $1 AND from_seq = $2 AND to_seq IS NULL`, cID, readd2).Scan(&n); err != nil || n != 1 {
		t.Fatalf("want c.md's live interval from %d, got %d (%v)", readd2, n, err)
	}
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
	if !strings.Contains(p.Detail, "overlaps an earlier range ending at") {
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

// 2e. A range holds the file's latest version (6.13 step 2 always keeps it).
// Review of #142: every interval row of b.md deleted, one range
// [add, head+1) recorded with the right change_count, b1 and b2 reclaimed.
// Nothing else is wrong (the rebuild does not expect a pruned file, no row
// names the reclaimed content, the content sample skips reclaimed rows), so
// before this check `--full` passed with b.md's head content gone.
func TestPrunedLatestVersionPastHead(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	bID, _, _ := e.fileRow("/kb/docs/b.md")
	e.exec(`DELETE FROM path_versions WHERE ref_id = 1 AND path_id = $1`, bID)
	e.addRange("/kb/docs/b.md", s["add"], e.head+1, 3) // add, chmod, modify2
	e.reclaim("b1\n")
	e.reclaim("b2\n")

	for _, opts := range []verify.Options{
		{Full: true, Seed: 5},                           // humverify --full
		{Full: true, Versions: -1, Seed: 5},             // every version rebuilt
		{Ref: "main", Full: true, Versions: 1, Seed: 5}, // head only
	} {
		rep := e.run(opts)
		p := wantProblem(t, rep, verify.ProblemPrunedLatest, "main", s["add"], "/kb/docs/b.md")
		want := fmt.Sprintf("pruned range %d to %d runs past head %d, so it holds the latest version", s["add"], e.head+1, e.head)
		if p.Detail != want {
			t.Fatalf("detail %q, want %q", p.Detail, want)
		}
		// It is the only problem: the other checks do not see it.
		for _, c := range rep.Checks {
			for _, q := range c.Problems {
				if q.Kind != verify.ProblemPrunedLatest {
					t.Fatalf("versions=%d: unexpected %s:\n%s", opts.Versions, q.Kind, dump(t, rep))
				}
			}
		}
	}
	// Not a whole-table check in sample mode.
	noProblem(t, e.run(verify.Options{Seed: 5, Checks: []string{verify.CheckTree}}), verify.ProblemPrunedLatest)
}

// 2e, inside the head: a range ending at or before head_seq with no interval
// of the file from its to_seq on. c.md is deleted at delete and never added
// back, so its closed [add, delete) is its latest version and pruning it is
// reported; once c.md comes back (an interval from a later version) the
// same range is fine. b.md: pruning [add, modify2) keeps the live
// [modify2, now); pruning [modify2, head] too (the live row removed, range
// to head+1) is past the head.
func TestPrunedLatestVersionClosed(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	e.prune("/kb/docs/deep/c.md", s["add"], s["delete"], 1)
	rep := e.fullTree()
	p := wantProblem(t, rep, verify.ProblemPrunedLatest, "main", s["add"], "/kb/docs/deep/c.md")
	want := fmt.Sprintf("pruned range %d to %d: no interval of the file from %d on, so it holds the latest version", s["add"], s["delete"], s["delete"])
	if p.Detail != want {
		t.Fatalf("detail %q, want %q", p.Detail, want)
	}
	if n := len(rep.Check(verify.CheckTree).Problems); n != 1 {
		t.Fatalf("want only that problem, got %d:\n%s", n, dump(t, rep))
	}

	e.commit(add("/kb/docs/deep/c.md", "c2\n"))
	wantOK(t, e.fullTree())

	// b.md: the earlier range keeps the live interval and passes.
	e.prune("/kb/docs/b.md", s["add"], s["modify2"], 2)
	wantOK(t, e.fullTree())
}

// 2e, per line: legacy/kb's a.md has a range [1, 2) and its live interval
// from 2 on that line; main's a.md intervals do not count for legacy. With
// legacy's live row gone, the range holds legacy's latest version even
// though main's a.md has an interval from 2 (modify) on.
func TestPrunedLatestVersionPerLine(t *testing.T) {
	e := newEnv(t)
	if s := e.history(); s["modify"] != 2 {
		t.Fatalf("history: main's a2 interval must start at 2, starts at %d", s["modify"])
	}
	if _, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "kb"); err != nil {
		t.Fatalf("legacy ref: %v", err)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i, content := range []string{"legacy 1\n", "legacy 2\n"} {
		info, err := e.svc.PutBlob(e.ctx, testBlobLevel, int64(len(content)), strings.NewReader(content))
		if err != nil {
			t.Fatalf("put blob: %v", err)
		}
		op := core.OpAdd
		if i > 0 {
			op = core.OpModify
		}
		msg := fmt.Sprintf("l%d", i+1)
		req := core.ImportedChangeset{Repo: "kb", GitSHA: gitSHA(msg), TreeSHA: gitSHA("tree " + msg),
			AuthorName: "Ann", AuthorEmail: "ann@example.com", AuthorTime: at, CommitterName: "Ann", CommitterEmail: "ann@example.com",
			CommitterTime: at, RawMessage: []byte(msg + "\n"),
			Files: []core.ImportedFile{{Path: "/kb/a.md", Op: op, Blob: &info.SHA256, Mode: core.ModeFile}}}
		if i > 0 {
			req.Parents = []core.SHA1{gitSHA(fmt.Sprintf("l%d", i))}
		}
		if _, err := e.svc.AppendImported(e.ctx, e.admin, req); err != nil {
			t.Fatalf("import %s: %v", msg, err)
		}
	}
	var legacy int16
	if err := e.pool.QueryRow(e.ctx, `SELECT ref_id FROM refs WHERE name = 'legacy/kb'`).Scan(&legacy); err != nil {
		t.Fatalf("legacy ref_id: %v", err)
	}
	aID, _, _ := e.fileRow("/kb/a.md")
	e.exec(`DELETE FROM path_versions WHERE ref_id = $1 AND path_id = $2 AND from_seq = 1 AND to_seq = 2`, legacy, aID)
	e.addRangeOn(legacy, "/kb/a.md", 1, 2, 1)
	wantOK(t, e.fullTree())

	// legacy's live a.md row gone (its content is no longer shown there, but
	// the range is what matters): reported on legacy, nothing on main.
	e.exec(`DELETE FROM path_versions WHERE ref_id = $1 AND path_id = $2 AND from_seq = 2`, legacy, aID)
	rep := e.fullTree()
	wantProblem(t, rep, verify.ProblemPrunedLatest, "legacy/kb", 1, "/kb/a.md")
	if ps := findProblem(rep, verify.CheckTree, verify.ProblemPrunedLatest, func(p verify.Problem) bool { return p.Chain != "legacy/kb" }); len(ps) != 0 {
		t.Fatalf("reported off legacy:\n%s", dump(t, rep))
	}
}

// 3. Content named by a path_versions row is reclaimed at every level: the
// live a2 (reported at every rebuilt version too) and the closed a1. A
// second, unreclaimed level of a2 makes a2 fine again.
func TestBlobReclaimedReported(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	e.reclaim("a2\n")
	e.reclaim("a1\n")

	// Every version rebuilt: both are reported by the rebuild (no Chain), at
	// the versions showing them, and not again by the whole-table check.
	rep := e.fullTree()
	p := wantProblem(t, rep, verify.ProblemBlobReclaimed, "", s["modify"], "/kb/a.md")
	if p.Blob != blobText("a2\n") {
		t.Fatalf("blob %s:\n%s", p.Blob, dump(t, rep))
	}
	if p := wantProblem(t, rep, verify.ProblemBlobReclaimed, "", s["add"], "/kb/a.md"); p.Blob != blobText("a1\n") {
		t.Fatalf("blob %s:\n%s", p.Blob, dump(t, rep))
	}
	if ps := findProblem(rep, verify.CheckTree, verify.ProblemBlobReclaimed, func(p verify.Problem) bool { return p.Chain != "" }); len(ps) != 0 {
		t.Fatalf("reported twice:\n%s", dump(t, rep))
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
	info, err := e.svc.PutBlob(e.ctx, testBlobLevel, int64(len(content)), strings.NewReader(content))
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

// 3, purged: content reclaimed and then hard-deleted by an admin (purged_at
// set on its reclaimed row) is not a retention error, in either mode. a1
// stays reclaimed only and is still reported.
func TestBlobReclaimedThenPurged(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	e.reclaim("a2\n")
	e.reclaim("a1\n")
	b := h("a2\n")
	e.exec(`UPDATE blobs SET purged_at = now() WHERE sha256 = $1`, b[:])

	for _, opts := range []verify.Options{
		{Full: true, Versions: -1, Seed: 5, Checks: []string{verify.CheckTree}},
		{Full: true, Versions: 1, Seed: 5, Checks: []string{verify.CheckTree}},
		{Versions: -1, Seed: 5, Checks: []string{verify.CheckTree}},
	} {
		rep := e.run(opts)
		if ps := findProblem(rep, verify.CheckTree, verify.ProblemBlobReclaimed, func(p verify.Problem) bool {
			return p.Blob == blobText("a2\n")
		}); len(ps) != 0 {
			t.Fatalf("purged a2 reported (full=%v versions=%d):\n%s", opts.Full, opts.Versions, dump(t, rep))
		}
		if ps := findProblem(rep, verify.CheckTree, verify.ProblemBlobReclaimed, func(p verify.Problem) bool {
			return p.Blob == blobText("a1\n") && p.Seq == s["add"]
		}); len(ps) != 1 {
			t.Fatalf("want a1 once (full=%v versions=%d):\n%s", opts.Full, opts.Versions, dump(t, rep))
		}
	}

	// Purging a1 too leaves nothing to report.
	b = h("a1\n")
	e.exec(`UPDATE blobs SET purged_at = now() WHERE sha256 = $1`, b[:])
	wantOK(t, e.fullTree())
	wantOK(t, e.run(verify.Options{Full: true, Versions: 1, Seed: 5, Checks: []string{verify.CheckTree}}))
}

// 3, Full with only the head rebuilt: the rebuild reports a2 at the head
// (no Chain); the whole-table check reports the closed a1 interval that no
// rebuilt version covers (Chain main), and not a2 again.
func TestBlobReclaimedFullNotTwice(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	e.reclaim("a2\n")
	e.reclaim("a1\n")

	rep := e.run(verify.Options{Full: true, Versions: 1, Seed: 5, Checks: []string{verify.CheckTree}})
	if p := wantProblem(t, rep, verify.ProblemBlobReclaimed, "", e.head, "/kb/a.md"); p.Blob != blobText("a2\n") {
		t.Fatalf("blob %s:\n%s", p.Blob, dump(t, rep))
	}
	if p := wantProblem(t, rep, verify.ProblemBlobReclaimed, "main", s["add"], "/kb/a.md"); p.Blob != blobText("a1\n") {
		t.Fatalf("blob %s:\n%s", p.Blob, dump(t, rep))
	}
	if n := len(findProblem(rep, verify.CheckTree, verify.ProblemBlobReclaimed, nil)); n != 2 {
		t.Fatalf("want 2 blob_reclaimed, got %d:\n%s", n, dump(t, rep))
	}
}

// 2b, against every earlier range, not only the previous one: A=[1,10),
// B=[2,3), C=[5,6). B ends before C starts, but A covers both: B and C are
// reported.
func TestPrunedRangeOverlapAllEarlier(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.addRange("/kb/a.md", 1, 10, 0)
	e.addRange("/kb/a.md", 2, 3, 0)
	e.addRange("/kb/a.md", 5, 6, 0)
	rep := e.fullTree()
	wantProblem(t, rep, verify.ProblemPrunedOverlap, "main", 2, "/kb/a.md")
	p := wantProblem(t, rep, verify.ProblemPrunedOverlap, "main", 5, "/kb/a.md")
	if !strings.Contains(p.Detail, "ending at 10") {
		t.Fatalf("detail %q", p.Detail)
	}
	if n := len(findProblem(rep, verify.CheckTree, verify.ProblemPrunedOverlap, nil)); n != 2 {
		t.Fatalf("want two overlaps, got %d:\n%s", n, dump(t, rep))
	}
}

// 1, bounds: the closed interval whose to_seq is the range's from_seq, and
// the live one starting at its to_seq, touch the range without overlapping
// it. b.md: [add, chmod) b1, pruned [chmod, modify2), [modify2, now) b2.
func TestPrunedRangeTouchingIntervalsPass(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	e.prune("/kb/docs/b.md", s["chmod"], s["modify2"], 1)
	bID, _, _ := e.fileRow("/kb/docs/b.md")
	var n int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM path_versions
	  WHERE ref_id = 1 AND path_id = $1 AND (to_seq = $2 OR from_seq = $3)`, bID, s["chmod"], s["modify2"]).Scan(&n); err != nil || n != 2 {
		t.Fatalf("want the two touching intervals, got %d (%v)", n, err)
	}
	wantOK(t, e.fullTree())
}

// Every pruned_ranges check joins on ref_id: a second line (legacy/kb) with
// the same file (same path_id) and a range over a version main also has is
// checked against its own intervals and change log only.
func TestPrunedRangesPerLine(t *testing.T) {
	e := newEnv(t)
	s := e.history()
	if s["add"] >= 2 || s["modify"] <= 1 {
		t.Fatalf("history: main's a1 interval [%d, %d) must cover version 1", s["add"], s["modify"])
	}
	if _, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "kb"); err != nil {
		t.Fatalf("legacy ref: %v", err)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i, content := range []string{"legacy 1\n", "legacy 2\n"} {
		info, err := e.svc.PutBlob(e.ctx, testBlobLevel, int64(len(content)), strings.NewReader(content))
		if err != nil {
			t.Fatalf("put blob: %v", err)
		}
		op := core.OpAdd
		if i > 0 {
			op = core.OpModify
		}
		msg := fmt.Sprintf("l%d", i+1)
		req := core.ImportedChangeset{Repo: "kb", GitSHA: gitSHA(msg), TreeSHA: gitSHA("tree " + msg),
			AuthorName: "Ann", AuthorEmail: "ann@example.com", AuthorTime: at, CommitterName: "Ann", CommitterEmail: "ann@example.com",
			CommitterTime: at, RawMessage: []byte(msg + "\n"),
			Files: []core.ImportedFile{{Path: "/kb/a.md", Op: op, Blob: &info.SHA256, Mode: core.ModeFile}}}
		if i > 0 {
			req.Parents = []core.SHA1{gitSHA(fmt.Sprintf("l%d", i))}
		}
		if _, err := e.svc.AppendImported(e.ctx, e.admin, req); err != nil {
			t.Fatalf("import %s: %v", msg, err)
		}
	}
	var legacy int16
	if err := e.pool.QueryRow(e.ctx, `SELECT ref_id FROM refs WHERE name = 'legacy/kb'`).Scan(&legacy); err != nil {
		t.Fatalf("legacy ref_id: %v", err)
	}
	aID, _, _ := e.fileRow("/kb/a.md")
	// Prune legacy's [1, 2): one change (the add). main's a.md has its own
	// interval and change at version 1, which must not count.
	e.exec(`DELETE FROM path_versions WHERE ref_id = $1 AND path_id = $2 AND from_seq = 1 AND to_seq = 2`, legacy, aID)
	e.addRangeOn(legacy, "/kb/a.md", 1, 2, 1)
	wantOK(t, e.fullTree())

	// A wrong change_count on legacy is reported on legacy, nothing on main.
	e.exec(`UPDATE pruned_ranges SET change_count = 5 WHERE ref_id = $1`, legacy)
	rep := e.fullTree()
	p := wantProblem(t, rep, verify.ProblemPrunedCount, "legacy/kb", 1, "/kb/a.md")
	if !strings.Contains(p.Detail, "change_count 5, change log 1") {
		t.Fatalf("detail %q", p.Detail)
	}
	if n := len(rep.Check(verify.CheckTree).Problems); n != 1 {
		t.Fatalf("want only that problem, got %d:\n%s", n, dump(t, rep))
	}
}
