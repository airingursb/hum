package verify_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/verify"
)

// allWithLevels is every check, level_coverage included (it is not in
// verify.AllChecks yet).
var allWithLevels = []string{verify.CheckContent, verify.CheckAudit, verify.CheckTree, verify.CheckLevels}

func lv(v int16) *int16 { return &v }

type rule struct {
	prefix string
	level  *int16
}

// setPolicy writes what a merge of /kb/.hum/policy.yaml at seq would
// compile to: one policy_sets row, its policy_rules, and policy_head.
func (e *env) setPolicy(seq int64, deflt *int16, rules ...rule) {
	e.t.Helper()
	e.exec(`INSERT INTO policy_sets (repo_id, source_seq, default_level, rule_count, created_at)
	  SELECT repo_id, $1, $2, $3, now() FROM repos WHERE name = 'kb'`, seq, deflt, len(rules))
	for i, r := range rules {
		e.exec(`INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, level)
		  SELECT repo_id, $1, $2, $3, $4 FROM repos WHERE name = 'kb'`, seq, i, r.prefix, r.level)
	}
	e.exec(`UPDATE policy_head SET version = $1, updated_at = now()`, seq)
}

// storeAt adds a blobs row (and its object) at level for content already
// stored at level 1, as the reclassify backfill would.
func (e *env) storeAt(level int16, content string) {
	e.t.Helper()
	sum := h(content)
	e.exec(`INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
	  SELECT sha256, $2, size, stored_size, compression, git_sha1, is_text, now() FROM blobs WHERE sha256 = $1 AND level = 1`, sum[:], level)
	b, err := os.ReadFile(e.objectFile(content))
	if err != nil {
		e.t.Fatal(err)
	}
	dst := filepath.Join(e.root, filepath.FromSlash(store.BlobKey(level, sum, false)))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) job(id, prefix string, state int) {
	e.t.Helper()
	e.exec(`INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, created_at)
	  VALUES ($1, $2, 1, 2, $3, $4, now())`, id, prefix, e.head, state)
}

func levelsOnly(o verify.Options) verify.Options {
	o.Checks = []string{verify.CheckLevels}
	return o
}

// pairs lists the (path, blob) of problems, sorted.
func pairs(ps []verify.Problem) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.Path+" "+p.Blob)
	}
	sort.Strings(out)
	return out
}

func pair(path, content string) string { return path + " " + blobText(content) }

func sorted(s ...string) []string {
	sort.Strings(s)
	return s
}

// The (path, content) pairs history() leaves under /kb/docs/ on main: b.md
// had b1 (twice: add, then a mode change) and b2; deep/c.md c1 (deleted
// since, still in history); deep/d.md d1.
var docsPairs = sorted(
	pair("/kb/docs/b.md", "b1\n"),
	pair("/kb/docs/b.md", "b2\n"),
	pair("/kb/docs/deep/c.md", "c1\n"),
	pair("/kb/docs/deep/d.md", "d1\n"),
)

func TestLevelCoverageNoPolicyPasses(t *testing.T) {
	e := newEnv(t)
	e.history()
	for _, o := range []verify.Options{{Full: true, Seed: 4}, {Seed: 4}, {Ratio: 1, Seed: 4}} {
		o.Checks = allWithLevels
		rep := e.run(o)
		wantOK(t, rep)
		c := rep.Check(verify.CheckLevels)
		// 7 distinct (path, content) pairs: a1, a2, b1, b2, c1, d1, run.sh.
		if c.Total != 7 || c.Checked < 1 || (o.Full || o.Ratio == 1) && c.Checked != c.Total {
			t.Fatalf("%+v: checked %d of %d\n%s", o, c.Checked, c.Total, dump(t, rep))
		}
		if !strings.Contains(rep.Summary, "level_coverage: ok [") {
			t.Fatalf("summary %q", rep.Summary)
		}
	}
	// A policy that names levels but raises nothing above where the content
	// is (repo default internal, a public subdirectory is not allowed below
	// it, so: everything internal) passes too.
	e.setPolicy(e.head, lv(1), rule{"/kb/docs/", nil})
	wantOK(t, e.run(levelsOnly(verify.Options{Full: true})))
}

func TestLevelCoverageRaisedPrefix(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.setPolicy(e.head, nil, rule{"/kb/docs/", lv(2)})

	rep := e.run(verify.Options{Full: true, Seed: 1, Checks: allWithLevels})
	c := rep.Check(verify.CheckLevels)
	if rep.OK || c.Status != verify.StatusFailed {
		t.Fatalf("raised prefix not reported:\n%s", dump(t, rep))
	}
	if got := pairs(c.Problems); !reflect.DeepEqual(got, docsPairs) {
		t.Fatalf("problems %v, want %v", got, docsPairs)
	}
	for _, p := range c.Problems {
		if p.Kind != verify.ProblemLevelNotCovered ||
			!strings.Contains(p.Detail, "needs level 2 (restricted)") || !strings.Contains(p.Detail, "stored at 1 (internal)") {
			t.Fatalf("problem %+v", p)
		}
	}
	// Only level_coverage fails: the stored content itself is fine.
	for _, name := range []string{verify.CheckContent, verify.CheckAudit, verify.CheckTree} {
		if s := rep.Check(name).Status; s != verify.StatusOK {
			t.Fatalf("%s: %s\n%s", name, s, dump(t, rep))
		}
	}
	if !strings.Contains(rep.Summary, "level_coverage: 4 problem(s), first level_not_covered /kb/docs/") {
		t.Fatalf("summary %q", rep.Summary)
	}

	// A newer policy set replaces the older one: the repo default raised to
	// restricted reports /kb/a.md and /kb/tools/run.sh too.
	e.setPolicy(e.head+1, lv(2))
	rep = e.run(levelsOnly(verify.Options{Full: true}))
	if c := rep.Check(verify.CheckLevels); len(c.Problems) != 7 {
		t.Fatalf("repo default 2: want all 7 references reported:\n%s", dump(t, rep))
	}
	// The policy file removed (no rules, no default): back to the deployment
	// default, nothing to report.
	e.setPolicy(e.head+2, nil)
	wantOK(t, e.run(levelsOnly(verify.Options{Full: true})))
}

func TestLevelCoverageStoredAtNewLevel(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.setPolicy(e.head, nil, rule{"/kb/docs/", lv(2)})

	// Backfill one content only: the others are still reported.
	e.storeAt(2, "b2\n")
	rep := e.run(levelsOnly(verify.Options{Full: true}))
	want := sorted(pair("/kb/docs/b.md", "b1\n"), pair("/kb/docs/deep/c.md", "c1\n"), pair("/kb/docs/deep/d.md", "d1\n"))
	if got := pairs(rep.Check(verify.CheckLevels).Problems); !reflect.DeepEqual(got, want) {
		t.Fatalf("after b2 at level 2: problems %v, want %v", got, want)
	}

	// Every content under the prefix also at level 2: every check passes,
	// the content check re-reading the new level-2 objects as well.
	for _, s := range []string{"b1\n", "c1\n", "d1\n"} {
		e.storeAt(2, s)
	}
	wantOK(t, e.run(verify.Options{Full: true, Seed: 2, Checks: allWithLevels}))

	// A level-2 row that retention reclaimed does not hold the content.
	sum := h("d1\n")
	e.exec(`UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1 AND level = 2`, sum[:])
	rep = e.run(levelsOnly(verify.Options{Full: true}))
	if got := pairs(rep.Check(verify.CheckLevels).Problems); !reflect.DeepEqual(got, []string{pair("/kb/docs/deep/d.md", "d1\n")}) {
		t.Fatalf("reclaimed level-2 row: problems %v", got)
	}

	// Content stored above the path's level is fine (a higher row is never
	// readable by fewer keys).
	e.storeAt(2, "a2\n")
	a2 := h("a2\n")
	e.exec(`DELETE FROM blobs WHERE sha256 = $1 AND level = 1`, a2[:])
	rep = e.run(levelsOnly(verify.Options{Full: true}))
	if ps := findProblem(rep, verify.CheckLevels, verify.ProblemLevelNotCovered, func(p verify.Problem) bool { return p.Path == "/kb/a.md" }); len(ps) != 0 {
		t.Fatalf("content above the path's level reported: %+v", ps)
	}
}

func TestLevelCoveragePendingReclassify(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.setPolicy(e.head, nil, rule{"/kb/docs/", lv(2)})

	// A pending job on the prefix: listed as pending, the check passes.
	e.job("j_01", "/kb/docs/", 1)
	rep := e.run(verify.Options{Full: true, Seed: 3, Checks: allWithLevels})
	wantOK(t, rep)
	c := rep.Check(verify.CheckLevels)
	if got := pairs(c.Pending); !reflect.DeepEqual(got, docsPairs) {
		t.Fatalf("pending %v, want %v", got, docsPairs)
	}
	for _, p := range c.Pending {
		if !strings.Contains(p.Detail, "reclassify job j_01 on /kb/docs/ to level 2 (restricted) is pending") {
			t.Fatalf("pending detail %q", p.Detail)
		}
	}
	if !strings.Contains(c.Note, "4 reference(s)") || !strings.Contains(rep.Summary, "4 pending reclassify") {
		t.Fatalf("note %q, summary %q", c.Note, rep.Summary)
	}

	// Running counts as unfinished too.
	e.exec(`UPDATE reclassify_jobs SET state = 2 WHERE job_id = 'j_01'`)
	wantOK(t, e.run(levelsOnly(verify.Options{Full: true})))

	// Done or failed: no excuse any more.
	for _, state := range []int{3, 5} {
		e.exec(`UPDATE reclassify_jobs SET state = $1 WHERE job_id = 'j_01'`, state)
		rep = e.run(levelsOnly(verify.Options{Full: true}))
		if c := rep.Check(verify.CheckLevels); rep.OK || len(c.Problems) != 4 || len(c.Pending) != 0 {
			t.Fatalf("job state %d:\n%s", state, dump(t, rep))
		}
	}

	// A job on a subdirectory only excuses that subdirectory.
	e.job("j_02", "/kb/docs/deep/", 1)
	rep = e.run(levelsOnly(verify.Options{Full: true}))
	c = rep.Check(verify.CheckLevels)
	if got := pairs(c.Problems); rep.OK || !reflect.DeepEqual(got, sorted(pair("/kb/docs/b.md", "b1\n"), pair("/kb/docs/b.md", "b2\n"))) {
		t.Fatalf("problems %v\n%s", got, dump(t, rep))
	}
	if got := pairs(c.Pending); !reflect.DeepEqual(got, sorted(pair("/kb/docs/deep/c.md", "c1\n"), pair("/kb/docs/deep/d.md", "d1\n"))) {
		t.Fatalf("pending %v", got)
	}
}

func TestLevelCoverageOpenDrafts(t *testing.T) {
	e := newEnv(t)
	e.history()
	d, err := e.svc.OpenDraft(e.ctx, e.admin, core.OpenDraftRequest{Title: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.WriteChanges(e.ctx, e.admin, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: d.Draft.Rev,
		Changes: []core.Change{add("/kb/secret/plan.md", "plan\n")}}); err != nil {
		t.Fatal(err)
	}
	e.setPolicy(e.head, nil, rule{"/kb/secret/", lv(2)})

	rep := e.run(levelsOnly(verify.Options{Full: true}))
	ps := rep.Check(verify.CheckLevels).Problems
	if len(ps) != 1 || ps[0].Path != "/kb/secret/plan.md" || ps[0].Blob != blobText("plan\n") ||
		!strings.Contains(ps[0].Detail, "open drafts only") {
		t.Fatalf("draft content not reported:\n%s", dump(t, rep))
	}

	// A draft that can no longer be merged is not a reference.
	e.exec(`UPDATE drafts SET state = 6 WHERE draft_id = $1`, d.Draft.ID)
	wantOK(t, e.run(levelsOnly(verify.Options{Full: true})))
}

func TestLevelCoverageFullAndSample(t *testing.T) {
	e := newEnv(t)
	var ch []core.Change
	for i := 0; i < 40; i++ {
		ch = append(ch, add(fmt.Sprintf("/kb/many/f%02d.txt", i), fmt.Sprintf("content %d\n", i)))
	}
	e.commit(ch...)
	e.commit(add("/kb/other.md", "other\n"))
	// Every reference under /kb/many/ is below its level, so the problem list
	// is exactly the sample.
	e.setPolicy(e.head, nil, rule{"/kb/many/", lv(2)})

	full := e.run(levelsOnly(verify.Options{Full: true}))
	fc := full.Check(verify.CheckLevels)
	if full.Mode != "full" || fc.Total != 41 || fc.Checked != 41 || len(fc.Problems) != 40 {
		t.Fatalf("full: checked %d of %d, %d problems\n%s", fc.Checked, fc.Total, len(fc.Problems), dump(t, full))
	}
	all := map[string]bool{}
	for _, p := range pairs(fc.Problems) {
		all[p] = true
	}

	opts := levelsOnly(verify.Options{Ratio: 0.3, Seed: 42})
	a, b := e.run(opts), e.run(opts)
	ca, cb := a.Check(verify.CheckLevels), b.Check(verify.CheckLevels)
	if a.Mode != "sample" || ca.Total != 41 || ca.Checked == 0 || ca.Checked >= ca.Total {
		t.Fatalf("sample: checked %d of %d", ca.Checked, ca.Total)
	}
	if !reflect.DeepEqual(pairs(ca.Problems), pairs(cb.Problems)) || ca.Checked != cb.Checked {
		t.Fatalf("same seed, different sample:\n%v\n%v", pairs(ca.Problems), pairs(cb.Problems))
	}
	// Every sampled reference but possibly /kb/other.md is a problem, and
	// every problem is one the full run found.
	if n := int64(len(ca.Problems)); n != ca.Checked && n != ca.Checked-1 {
		t.Fatalf("sample checked %d, reported %d", ca.Checked, n)
	}
	for _, p := range pairs(ca.Problems) {
		if !all[p] {
			t.Fatalf("sample reported %s, which full did not", p)
		}
	}
	if ca.Status != verify.StatusFailed {
		t.Fatalf("sample status %s", ca.Status)
	}

	// Some other seed picks another sample.
	differs := false
	for seed := int64(43); seed < 53 && !differs; seed++ {
		o := levelsOnly(verify.Options{Ratio: 0.3, Seed: seed})
		differs = !reflect.DeepEqual(pairs(e.run(o).Check(verify.CheckLevels).Problems), pairs(ca.Problems))
	}
	if !differs {
		t.Fatal("ten other seeds all picked the same sample")
	}

	// A ratio too small to pick anything still checks one reference.
	tiny := e.run(levelsOnly(verify.Options{Ratio: 1e-9, Seed: 42}))
	if c := tiny.Check(verify.CheckLevels); c.Checked != 1 || c.Total != 41 {
		t.Fatalf("tiny ratio: checked %d of %d", c.Checked, c.Total)
	}
}

// Options.Levels is the level config the policy is compiled with.
func TestLevelCoverageLevelConfig(t *testing.T) {
	e := newEnv(t)
	e.history()
	strict := core.DefaultLevelConfig()
	strict.Default = 2
	rep := e.run(levelsOnly(verify.Options{Full: true, Levels: &strict}))
	if c := rep.Check(verify.CheckLevels); len(c.Problems) != 7 {
		t.Fatalf("default level 2: want every reference reported:\n%s", dump(t, rep))
	}

	// A level config that does not know a level the policy names cannot
	// compile it: the check errors rather than guessing.
	e.setPolicy(e.head, nil, rule{"/kb/docs/", lv(2)})
	two := core.LevelConfig{Levels: []core.LevelDef{{ID: 0, Name: "public"}, {ID: 1, Name: "internal"}}, Default: 1, KeyDefault: 1}
	rep = e.run(levelsOnly(verify.Options{Full: true, Levels: &two}))
	if c := rep.Check(verify.CheckLevels); rep.OK || c.Status != verify.StatusError || !strings.Contains(c.Error, "unknown level 2") {
		t.Fatalf("unknown level:\n%s", dump(t, rep))
	}
}

func TestLevelCoverageNotDefault(t *testing.T) {
	for _, c := range verify.AllChecks {
		if c == verify.CheckLevels {
			t.Fatal("level_coverage joined AllChecks: update tools/humverify's test of the default run and the README")
		}
	}
	e := newEnv(t)
	if rep := e.run(verify.Options{}); rep.Check(verify.CheckLevels) != nil {
		t.Fatal("level_coverage ran without being asked for")
	}
	if _, err := verify.Run(e.ctx, e.pool, e.objs, verify.Options{Checks: []string{"levels"}}); err == nil || !strings.Contains(err.Error(), "level_coverage") {
		t.Fatalf("unknown check error %v", err)
	}
}
