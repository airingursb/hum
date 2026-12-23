package verify_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store/verify"
)

// jobTo adds a reclassify job on prefix to level to, in state.
func (e *env) jobTo(id, prefix string, to int16, state int) {
	e.t.Helper()
	e.exec(`INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, created_at)
	  VALUES ($1, $2, 1, $3, $4, $5, now())`, id, prefix, to, e.head, state)
}

// write writes changes to an open draft and returns its new rev.
func (e *env) write(id string, rev int, ch ...core.Change) int {
	e.t.Helper()
	w, err := e.svc.WriteChanges(e.ctx, e.admin, core.WriteChangesRequest{DraftID: id, ExpectedRev: rev, Changes: ch})
	if err != nil {
		e.t.Fatalf("write: %v", err)
	}
	return w.Rev
}

func (e *env) openDraft() (string, int) {
	e.t.Helper()
	d, err := e.svc.OpenDraft(e.ctx, e.admin, core.OpenDraftRequest{Title: "d"})
	if err != nil {
		e.t.Fatal(err)
	}
	return d.Draft.ID, d.Draft.Rev
}

var (
	bPairs    = sorted(pair("/kb/docs/b.md", "b1\n"), pair("/kb/docs/b.md", "b2\n"))
	deepPairs = sorted(pair("/kb/docs/deep/c.md", "c1\n"), pair("/kb/docs/deep/d.md", "d1\n"))
)

func wantLevels(t *testing.T, rep verify.Report, problems, pending []string) {
	t.Helper()
	c := rep.Check(verify.CheckLevels)
	if c == nil || c.Status == verify.StatusError {
		t.Fatalf("level_coverage did not finish:\n%s", dump(t, rep))
	}
	if got := pairs(c.Problems); !reflect.DeepEqual(got, problems) && (len(got) != 0 || len(problems) != 0) {
		t.Fatalf("problems %v, want %v\n%s", got, problems, dump(t, rep))
	}
	if got := pairs(c.Pending); !reflect.DeepEqual(got, pending) && (len(got) != 0 || len(pending) != 0) {
		t.Fatalf("pending %v, want %v\n%s", got, pending, dump(t, rep))
	}
	if ok := len(problems) == 0; rep.OK != ok {
		t.Fatalf("report ok %v, want %v\n%s", rep.OK, ok, dump(t, rep))
	}
}

// A finished job on a nested prefix decides the paths under it, even while a
// job on an outer prefix is still running: the outer job does not hide that
// the inner backfill ended without copying the content.
func TestLevelCoverageNestedJobs(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.setPolicy(e.head, nil, rule{"/kb/docs/", lv(2)})
	e.jobTo("j_outer", "/kb/docs/", 2, 2) // running
	e.jobTo("j_inner", "/kb/docs/deep/", 2, 3)

	// Inner done but its content still at level 1: failures; b.md, only
	// under the outer job, is pending.
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), deepPairs, bPairs)

	// Inner failed: the same.
	e.exec(`UPDATE reclassify_jobs SET state = 5 WHERE job_id = 'j_inner'`)
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), deepPairs, bPairs)

	// A newer open job on the inner prefix: pending again, and the detail
	// names it, not the failed one.
	e.jobTo("j_inner2", "/kb/docs/deep/", 2, 1)
	e.exec(`UPDATE reclassify_jobs SET source_seq = source_seq + 1 WHERE job_id = 'j_inner2'`)
	rep := e.run(levelsOnly(verify.Options{Full: true}))
	wantLevels(t, rep, nil, docsPairs)
	for _, p := range rep.Check(verify.CheckLevels).Pending {
		if strings.HasPrefix(p.Path, "/kb/docs/deep/") && !strings.Contains(p.Detail, "j_inner2 on /kb/docs/deep/") {
			t.Fatalf("pending detail %q", p.Detail)
		}
	}

	// Both inner jobs superseded: the outer running job is the longest
	// remaining, and it excuses everything under /kb/docs/.
	e.exec(`UPDATE reclassify_jobs SET state = 4 WHERE job_id IN ('j_inner', 'j_inner2')`)
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), nil, docsPairs)

	// Outer done too: everything fails.
	e.exec(`UPDATE reclassify_jobs SET state = 3 WHERE job_id = 'j_outer'`)
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), docsPairs, nil)
}

// A job prefix ends with "/": a job on /kb/docs/ does not cover /kb/docsx/.
func TestLevelCoverageJobPrefixBoundary(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.commit(add("/kb/docsx/e.md", "e1\n"))
	e.setPolicy(e.head, nil, rule{"/kb/docs/", lv(2)}, rule{"/kb/docsx/", lv(2)})
	e.jobTo("j_docs", "/kb/docs/", 2, 1)
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), []string{pair("/kb/docsx/e.md", "e1\n")}, docsPairs)
}

// An unfinished job excuses only when its target level reaches the level the
// path needs now.
func TestLevelCoverageJobTargetLevel(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.setPolicy(e.head, nil, rule{"/kb/docs/", lv(2)})
	e.jobTo("j_low", "/kb/docs/", 1, 2)
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), docsPairs, nil)

	e.exec(`UPDATE reclassify_jobs SET to_level = 2 WHERE job_id = 'j_low'`)
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), nil, docsPairs)
}

// Every revision of an open draft is a reference (draft/<id>@rN reads it),
// not only the newest.
func TestLevelCoverageDraftRevisions(t *testing.T) {
	e := newEnv(t)
	e.history()
	id, rev := e.openDraft()
	rev = e.write(id, rev, add("/kb/secret/plan.md", "v1\n"))
	e.write(id, rev, modify("/kb/secret/plan.md", "v1\n", "v2\n"))
	e.setPolicy(e.head, nil, rule{"/kb/secret/", lv(2)})

	rep := e.run(levelsOnly(verify.Options{Full: true}))
	wantLevels(t, rep, sorted(pair("/kb/secret/plan.md", "v1\n"), pair("/kb/secret/plan.md", "v2\n")), nil)
	for _, p := range rep.Check(verify.CheckLevels).Problems {
		if !strings.Contains(p.Detail, "open drafts only") {
			t.Fatalf("detail %q", p.Detail)
		}
	}

	// The current content backfilled: the earlier revision still fails.
	e.storeAt(2, "v2\n")
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), []string{pair("/kb/secret/plan.md", "v1\n")}, nil)

	// A draft that can no longer be merged: none of its revisions count.
	e.exec(`UPDATE drafts SET state = 7 WHERE draft_id = $1`, id)
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), nil, nil)
}

// The base_blob of an open draft's file is a reference: it is the common
// ancestor of the three-way merge, read when the draft merges, also after
// the line no longer has it (here: its interval pruned by retention).
func TestLevelCoverageDraftBase(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.commit(add("/kb/secret/s.md", "s1\n"))
	id, rev := e.openDraft()
	e.write(id, rev, modify("/kb/secret/s.md", "s1\n", "s2\n"))
	e.commit(modify("/kb/secret/s.md", "s1\n", "s3\n"))
	s1 := h("s1\n")
	e.exec(`DELETE FROM path_versions WHERE blob = $1`, s1[:])
	e.setPolicy(e.head, nil, rule{"/kb/secret/", lv(2)})

	rep := e.run(levelsOnly(verify.Options{Full: true}))
	wantLevels(t, rep, sorted(pair("/kb/secret/s.md", "s1\n"), pair("/kb/secret/s.md", "s2\n"), pair("/kb/secret/s.md", "s3\n")), nil)
	for _, p := range rep.Check(verify.CheckLevels).Problems {
		if draftOnly := p.Blob != blobText("s3\n"); strings.Contains(p.Detail, "open drafts only") != draftOnly {
			t.Fatalf("problem %+v: draft only should be %v", p, draftOnly)
		}
	}
}

// /<repo>/.hum/policy.yaml and merge.yaml have the highest level the repo's
// policy names, so raising any prefix raises them, while the reclassify
// jobs are on the raised prefix only. Any unfinished job of the repo that
// reaches the level excuses them; once the jobs finish they must have been
// copied too.
func TestLevelCoveragePolicyFile(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.commit(add("/kb/.hum/policy.yaml", "# policy\n"), add("/kb/.hum/merge.yaml", "rules: []\n"), add("/kb/.hum/notes.md", "n\n"))
	if _, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: "other"}); err != nil {
		t.Fatal(err)
	}
	e.setPolicy(e.head, nil, rule{"/kb/docs/", lv(2)})
	files := sorted(pair("/kb/.hum/merge.yaml", "rules: []\n"), pair("/kb/.hum/policy.yaml", "# policy\n"))

	// No job: the policy files fail with the prefix (notes.md stays internal).
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), sorted(append(append([]string{}, files...), docsPairs...)...), nil)

	// A job of another repo, or one below the level, excuses nothing.
	e.jobTo("j_other", "/other/x/", 2, 1)
	e.jobTo("j_low", "/kb/tools/", 1, 1)
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), sorted(append(append([]string{}, files...), docsPairs...)...), nil)

	// The job of the raised prefix: the policy files are pending with it.
	e.jobTo("j_docs", "/kb/docs/", 2, 2)
	rep := e.run(levelsOnly(verify.Options{Full: true}))
	wantLevels(t, rep, nil, sorted(append(append([]string{}, files...), docsPairs...)...))
	for _, p := range rep.Check(verify.CheckLevels).Pending {
		policyFile := strings.Contains(p.Path, "/.hum/")
		if !strings.Contains(p.Detail, "j_docs on /kb/docs/") || strings.Contains(p.Detail, "policy file") != policyFile {
			t.Fatalf("pending %s detail %q", p.Path, p.Detail)
		}
	}

	// Done: no excuse; the backfill had to copy them too.
	e.exec(`UPDATE reclassify_jobs SET state = 3 WHERE job_id = 'j_docs'`)
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), sorted(append(append([]string{}, files...), docsPairs...)...), nil)
	for _, s := range []string{"# policy\n", "rules: []\n", "b1\n", "b2\n", "c1\n", "d1\n"} {
		e.storeAt(2, s)
	}
	wantLevels(t, e.run(levelsOnly(verify.Options{Full: true})), nil, nil)
}

// With the default level config (Options.Levels nil), a level in
// levels_used the config does not know ends the check with an error.
func TestLevelCoverageLevelsUsed(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.exec(`INSERT INTO levels_used (level, first_used) VALUES (3, now())`)
	rep := e.run(levelsOnly(verify.Options{Full: true}))
	if c := rep.Check(verify.CheckLevels); rep.OK || c.Status != verify.StatusError ||
		!strings.Contains(c.Error, "levels_used has level(s) 3") || c.Checked != 0 {
		t.Fatalf("unknown used level:\n%s", dump(t, rep))
	}

	// A config passed in is the caller's: it is used as given.
	four := core.DefaultLevelConfig()
	four.Levels = append(four.Levels, core.LevelDef{ID: 3, Name: "secret"})
	wantOK(t, e.run(levelsOnly(verify.Options{Full: true, Levels: &four})))
}

// The check's own statement_timeout ends it with an error, not a hang.
func TestLevelCoverageStatementTimeout(t *testing.T) {
	e := newEnv(t)
	e.history()
	lock, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(e.ctx) //nolint:errcheck
	if _, err := lock.Exec(e.ctx, `LOCK TABLE path_versions IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rep := e.run(levelsOnly(verify.Options{Full: true, LevelsStatementTimeout: 200 * time.Millisecond}))
	c := rep.Check(verify.CheckLevels)
	if rep.OK || c.Status != verify.StatusError || !strings.Contains(c.Error, "statement_timeout of 200ms") {
		t.Fatalf("timeout:\n%s", dump(t, rep))
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %s", d)
	}
	if err := lock.Rollback(e.ctx); err != nil {
		t.Fatal(err)
	}
	wantOK(t, e.run(levelsOnly(verify.Options{Full: true, LevelsStatementTimeout: 200 * time.Millisecond})))
}

// Rows come back unordered; the listed problems and pending entries are the
// first MaxProblems by (path, blob), the same on every run.
func TestLevelCoverageProblemsCapped(t *testing.T) {
	e := newEnv(t)
	var ch []core.Change
	for i := 39; i >= 0; i-- {
		ch = append(ch, add(fmt.Sprintf("/kb/many/f%02d.txt", i), fmt.Sprintf("content %d\n", i)))
	}
	e.commit(ch...)
	e.setPolicy(e.head, nil, rule{"/kb/many/", lv(2)})
	want := []string{
		pair("/kb/many/f00.txt", "content 0\n"),
		pair("/kb/many/f01.txt", "content 1\n"),
		pair("/kb/many/f02.txt", "content 2\n"),
	}
	opts := levelsOnly(verify.Options{Full: true, MaxProblems: 3})
	for i := 0; i < 2; i++ {
		rep := e.run(opts)
		c := rep.Check(verify.CheckLevels)
		if got := pairs(c.Problems); !reflect.DeepEqual(got, want) || c.Truncated != 37 || c.Status != verify.StatusFailed {
			t.Fatalf("problems %v, truncated %d\n%s", got, c.Truncated, dump(t, rep))
		}
		if !strings.Contains(rep.Summary, "level_coverage: 40 problem(s), first level_not_covered /kb/many/f00.txt") {
			t.Fatalf("summary %q", rep.Summary)
		}
	}

	e.jobTo("j_many", "/kb/many/", 2, 1)
	rep := e.run(opts)
	c := rep.Check(verify.CheckLevels)
	if got := pairs(c.Pending); !rep.OK || !reflect.DeepEqual(got, want) || !strings.Contains(c.Note, "40 reference(s)") {
		t.Fatalf("pending %v, note %q\n%s", got, c.Note, dump(t, rep))
	}
}
