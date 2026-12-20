package gitbridge

import (
	"context"
	"crypto/sha256"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Confidentiality levels in the bridge (#130 S-4, DECISIONS D43 Q10):
// imports store content at the level of its path, exports refuse a repo
// with paths above its export_max_level.

func levelsOf(fc *fakeCore, content string) map[core.Level]bool {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.blobLevels[sha256.Sum256([]byte(content))]
}

func sameLevels(got map[core.Level]bool, want ...core.Level) bool {
	if len(got) != len(want) {
		return false
	}
	for _, l := range want {
		if !got[l] {
			return false
		}
	}
	return true
}

func TestImportStoresContentAtPathLevel(t *testing.T) {
	r := newTestRepo(t)
	r.write("README.md", "readme\n")
	r.write("pub/notes.md", "public notes\n")
	r.write("secret/key.txt", "top secret\n")
	r.write("dup.txt", "same bytes\n")
	r.write("secret/dup.txt", "same bytes\n")
	r.commit("init")
	r.write("secret/key.txt", "rotated secret\n")
	d := r.date()
	gitIn(t, r.dir, nil, d, "add", "-A")
	gitIn(t, r.dir, nil, d, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("3", 40)+",secret/sub")
	gitIn(t, r.dir, nil, d, "commit", "-q", "-m", "rotate and add a submodule pointer")

	fc := newFakeCore()
	fc.addRepo("hum")
	fc.levels["/hum/secret/"] = 2
	fc.levels["/hum/pub/"] = 0
	b := newBridge(t, fc)
	res, err := b.Import(context.Background(), levelAdmin, ImportRequest{Repo: "hum", RemoteURL: r.dir})
	if err != nil {
		t.Fatal(err)
	}
	if res.TreeMismatches != 0 || res.CommitsImported != 2 {
		t.Fatalf("result %+v", res)
	}
	for _, c := range []struct {
		content string
		want    []core.Level
	}{
		{"readme\n", []core.Level{1}},
		{"public notes\n", []core.Level{0}},
		{"top secret\n", []core.Level{2}},
		{"rotated secret\n", []core.Level{2}},
		// The same git blob under paths of two levels is stored at both:
		// no dedup across levels (13.4).
		{"same bytes\n", []core.Level{1, 2}},
		// A gitlink's content (the commit id) takes the level of its path.
		{strings.Repeat("3", 40), []core.Level{2}},
	} {
		if got := levelsOf(fc, c.content); !sameLevels(got, c.want...) {
			t.Errorf("%q stored at levels %v, want %v", c.content, got, c.want)
		}
	}
}

func lvl(l core.Level) *core.Level { return &l }

// levelAdmin is admin at level 2, so it reaches the level 2 prefixes these
// tests put in repo policies, as checkCaller requires.
var levelAdmin = func() core.Caller {
	c := admin
	c.MaxLevel = 2
	return c
}()

func requireExportRefused(t *testing.T, err error, paths int, hidden ...string) {
	t.Helper()
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.PathForbidden {
		t.Fatalf("export error %v, want PATH_FORBIDDEN", err)
	}
	if ce.Details != nil {
		t.Fatalf("details %+v, want none (they would name a path)", ce.Details)
	}
	if want := " " + strconv.Itoa(paths) + " path(s) "; !strings.Contains(ce.Message, want) {
		t.Fatalf("message %q does not count %d paths", ce.Message, paths)
	}
	for _, h := range hidden {
		if strings.Contains(ce.Message, h) {
			t.Fatalf("message %q names restricted path part %q", ce.Message, h)
		}
	}
	if code, msg := jobError(err); code != apierr.PathForbidden || msg != ce.Message {
		t.Fatalf("job error %s %q", code, msg)
	}
}

func TestExportRefusedAboveExportMaxLevel(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	fc.repos["kb"].ExportMaxLevel = lvl(1)
	fc.levels["/kb/docs/"] = 2 // docs/a.md, then docs/a.md/inner.md
	remote := bareRemote(t)
	b := newBridge(t, fc)
	res, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	requireExportRefused(t, err, 2, "docs", "a.md", "inner")
	if res.Pushed || res.CommitsWritten != 0 || len(fc.records) != 0 {
		t.Fatalf("refused export still wrote: %+v, %d records", res, len(fc.records))
	}
	if refs := gitIn(t, remote, nil, "", "for-each-ref"); refs != "" {
		t.Fatalf("remote got refs: %s", refs)
	}
	// Without push the export is refused the same way.
	if _, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb"}); err == nil {
		t.Fatal("export without push not refused")
	}
}

func TestExportWithinExportMaxLevel(t *testing.T) {
	needGit(t)
	for _, c := range []struct {
		name string
		max  *core.Level
		def  core.Level // LevelConfig.Default
	}{
		{"at the limit", lvl(2), 1},
		// NULL export_max_level is the deployment default level (0004,
		// openapi Repo, design 06), here 2.
		{"null, default at the level", nil, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			fc := newFakeCore()
			seedHistory(fc)
			fc.repos["kb"].ExportMaxLevel = c.max
			fc.levels["/kb/docs/"] = 2
			fc.levelConfig = &core.LevelConfig{Levels: core.DefaultLevelConfig().Levels, Default: c.def, KeyDefault: 1}
			remote := bareRemote(t)
			b := newBridge(t, fc)
			res, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
			if err != nil {
				t.Fatal(err)
			}
			if res.CommitsWritten != 3 || !res.Pushed {
				t.Fatalf("result %+v", res)
			}
		})
	}
}

// A NULL export_max_level is the deployment default level, not "no limit"
// (#172 review): with the default deployment (default level 1), a level 2
// prefix and a caller at 2, the level 2 content is not pushed.
func TestExportNullMaxLevelIsDeploymentDefault(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	fc.hideAbove = true
	seedHistory(fc)
	fc.repos["kb"].ExportMaxLevel = nil
	fc.levels["/kb/docs/"] = 2 // docs/a.md, then docs/a.md/inner.md
	remote := bareRemote(t)
	b := newBridge(t, fc)
	res, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	requireExportRefused(t, err, 2, "docs", "a.md", "inner")
	var ce *core.Error
	if errors.As(err, &ce) && !strings.Contains(ce.Message, "export level limit 1 (the deployment default") {
		t.Fatalf("message %q does not name the default limit", ce.Message)
	}
	if res.Pushed || res.CommitsWritten != 0 || len(fc.records) != 0 {
		t.Fatalf("refused export still wrote: %+v, %d records", res, len(fc.records))
	}
	if refs := gitIn(t, remote, nil, "", "for-each-ref"); refs != "" {
		t.Fatalf("remote got refs: %s", refs)
	}

	// A level raised during the export is judged against the default too:
	// the checks before each commit and push use the same limit.
	fc = newFakeCore()
	seedHistory(fc)
	remote = bareRemote(t)
	b = newBridge(t, fc)
	afterLevelCheck(t, func() { setLevel(fc, "/kb/link", 2) })
	res, err = b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	requireExportRefused(t, err, 1, "link")
	if res.Pushed || len(fc.records) != 0 {
		t.Fatalf("stopped export still wrote: %+v, %d records", res, len(fc.records))
	}
	if refs := gitIn(t, remote, nil, "", "for-each-ref"); refs != "" {
		t.Fatalf("remote got refs: %s", refs)
	}
}

// A restricted path only in history is refused when the export would write
// that history, and not once the commits holding it are already exported.
func TestExportMaxLevelChecksWhatIsWritten(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc) // /kb/README.md is deleted in the last changeset
	fc.levels["/kb/README.md"] = 2
	fc.repos["kb"].ExportMaxLevel = lvl(1)
	b := newBridge(t, fc)
	_, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb"})
	requireExportRefused(t, err, 1, "README")

	fc.repos["kb"].ExportMaxLevel = lvl(2)
	if res, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb"}); err != nil || res.CommitsWritten != 3 {
		t.Fatalf("export at limit 2 %+v %v", res, err)
	}
	fc.repos["kb"].ExportMaxLevel = lvl(1)
	fc.commitMain("more docs", ada(), t0.Add(10*time.Minute), map[string]*string{"/kb/bin/more": ptr("more\n")})
	res, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb"})
	if err != nil || res.CommitsWritten != 1 {
		t.Fatalf("incremental export %+v %v", res, err)
	}

	// A restricted path in the tree the next commit is built on is refused
	// even though the new changeset does not touch it.
	fc.levels["/kb/bin/"] = 2
	fc.commitMain("unrelated", ada(), t0.Add(11*time.Minute), map[string]*string{"/kb/link2": ptr("l:bin/run")})
	_, err = b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb"})
	requireExportRefused(t, err, 2, "bin", "run", "more")
}

// afterLevelCheck runs f once between checkLevels and the first build.
func afterLevelCheck(t *testing.T, f func()) {
	t.Helper()
	testHookAfterLevelCheck = func() {
		testHookAfterLevelCheck = nil
		f()
	}
	t.Cleanup(func() { testHookAfterLevelCheck = nil })
}

// setLevel changes the policy: the level of prefix and the policy version.
func setLevel(fc *fakeCore, prefix string, l core.Level) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.levels[prefix] = l
	fc.policyVersion++
}

func remoteLog(t *testing.T, remote string) string {
	t.Helper()
	return gitIn(t, remote, nil, "", "log", "--all", "--name-only", "--format=%H")
}

// A changeset above the limit merged after the check and before the push is
// not exported: the export stops at the head the check saw.
func TestExportStopsAtCheckedHead(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	fc.repos["kb"].ExportMaxLevel = lvl(1)
	fc.levels["/kb/secret/"] = 2
	remote := bareRemote(t)
	b := newBridge(t, fc)
	var late core.Changeset
	afterLevelCheck(t, func() {
		late = fc.commitMain("late secret", ada(), t0.Add(10*time.Minute), map[string]*string{"/kb/secret/key": ptr("k\n")})
	})
	res, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	if late.Seq == 0 {
		t.Fatal("hook did not run")
	}
	if res.CommitsWritten != 3 || !res.Pushed || res.ToSeq >= late.Seq {
		t.Fatalf("result %+v, late changeset at %d", res, late.Seq)
	}
	for _, rec := range fc.records {
		if rec.Seq >= late.Seq || rec.SkippedThrough >= late.Seq {
			t.Fatalf("late changeset recorded: %+v", rec)
		}
	}
	if log := remoteLog(t, remote); strings.Contains(log, "secret") {
		t.Fatalf("restricted path pushed:\n%s", log)
	}
	// The next export sees it and refuses.
	_, err = b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	requireExportRefused(t, err, 1, "secret", "key")
}

// The policy raises the level of a path a pending changeset writes after the
// check: apply checks again and nothing is pushed.
func TestExportStopsWhenChangesetPathRaised(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	fc.repos["kb"].ExportMaxLevel = lvl(1)
	remote := bareRemote(t)
	b := newBridge(t, fc)
	afterLevelCheck(t, func() { setLevel(fc, "/kb/link", 2) }) // added by the second kb changeset
	res, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	requireExportRefused(t, err, 1, "link")
	if res.Pushed || res.CommitsWritten != 0 || len(fc.records) != 0 {
		t.Fatalf("stopped export still wrote: %+v, %d records", res, len(fc.records))
	}
	if refs := gitIn(t, remote, nil, "", "for-each-ref"); refs != "" {
		t.Fatalf("remote got refs: %s", refs)
	}
}

// The policy raises the level of a file of the starting tree that no new
// changeset touches: the check before the push stops the export.
func TestExportStopsWhenStartTreePathRaised(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	remote := bareRemote(t)
	b := newBridge(t, fc)
	first, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	fc.repos["kb"].ExportMaxLevel = lvl(1)
	fc.commitMain("unrelated", ada(), t0.Add(10*time.Minute), map[string]*string{"/kb/new.md": ptr("new\n")})
	records := len(fc.records)
	afterLevelCheck(t, func() { setLevel(fc, "/kb/bin/", 2) })
	res, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	requireExportRefused(t, err, 1, "bin", "run")
	if res.Pushed || len(fc.records) != records {
		t.Fatalf("stopped export still wrote: %+v, %d records", res, len(fc.records)-records)
	}
	if head := gitIn(t, remote, nil, "", "rev-parse", "refs/heads/main"); head != first.Head {
		t.Fatalf("remote moved to %s, want %s", head, first.Head)
	}
}

// Files a retention rule keeps out of the export are checked too (12.4),
// including those already in the starting tree.
func TestExportMaxLevelChecksRetentionSkipped(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	fc.setRetention("kb", 0, core.RetentionRule{Ord: 1, Pattern: "bin/**", KeepVersions: 1, Export: core.ExportSkip})
	b := newBridge(t, fc)
	if _, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb"}); err != nil {
		t.Fatal(err)
	}
	fc.levels["/kb/bin/"] = 2
	fc.repos["kb"].ExportMaxLevel = lvl(1)
	fc.commitMain("unrelated", ada(), t0.Add(10*time.Minute), map[string]*string{"/kb/new.md": ptr("new\n")})
	_, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb"})
	requireExportRefused(t, err, 1, "bin", "run")
}

// The export reads the repo as the caller, and reads hide files above the
// caller's max_level (K-3, hideAbove here). A hidden file would be neither
// checked nor exported and the commit ids would depend on the caller's
// level, so the caller must reach the highest level the repo's policy uses,
// not the highest level of the level config.
func TestExportCallerLevelAgainstRepoPolicy(t *testing.T) {
	needGit(t)
	// levelFake is seedHistory with reads hiding like K-3, export_max_level
	// limit and the given policy prefixes.
	levelFake := func(limit *core.Level, policy map[string]core.Level) *fakeCore {
		fc := newFakeCore()
		fc.hideAbove = true
		seedHistory(fc)
		fc.repos["kb"].ExportMaxLevel = limit
		for p, l := range policy {
			fc.levels[p] = l
		}
		return fc
	}
	requireNothingWritten := func(t *testing.T, fc *fakeCore, res ExportResult, remote string) {
		t.Helper()
		if res.Pushed || res.CommitsWritten != 0 || len(fc.records) != 0 {
			t.Fatalf("refused export still wrote: %+v, %d records", res, len(fc.records))
		}
		if refs := gitIn(t, remote, nil, "", "for-each-ref"); refs != "" {
			t.Fatalf("remote got refs: %s", refs)
		}
	}

	// Default deployment (levels 0/1/2), no policy on the repo, key at the
	// default level 1: exported, with or without export_max_level. Another
	// repo's level 2 prefix does not count.
	for _, limit := range []*core.Level{nil, lvl(1)} {
		fc := levelFake(limit, map[string]core.Level{"/other/secret/": 2})
		remote := bareRemote(t)
		res, err := newBridge(t, fc).Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
		if err != nil || res.CommitsWritten != 3 || !res.Pushed {
			t.Fatalf("no policy, limit %v: %+v %v", limit, res, err)
		}
	}

	// A level 2 prefix in the repo, caller at 1: refused before anything is
	// written, whatever export_max_level is.
	for _, limit := range []*core.Level{nil, lvl(1), lvl(2)} {
		fc := levelFake(limit, map[string]core.Level{"/kb/docs/": 2})
		remote := bareRemote(t)
		res, err := newBridge(t, fc).Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
		requireCallerRefused(t, err, 1, 2, "docs", "a.md")
		requireNothingWritten(t, fc, res, remote)
	}

	// Caller at 2, export_max_level 1, level 2 content: refused for the
	// paths above the limit.
	fc := levelFake(lvl(1), map[string]core.Level{"/kb/docs/": 2})
	remote := bareRemote(t)
	res, err := newBridge(t, fc).Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	requireExportRefused(t, err, 2, "docs", "a.md", "inner")
	requireNothingWritten(t, fc, res, remote)

	// Caller at 2, a level 2 rule with no file under its prefix,
	// export_max_level 1. The rule lives in the repo's .hum/policy.yaml,
	// whose level is the highest level the policy names (D43 Q2), here 2:
	// that file is above the limit, so the export is refused even though no
	// file under the rule's prefix exists (12.4).
	fc = levelFake(lvl(1), map[string]core.Level{"/kb/secret/": 2})
	fc.levelConfig = &core.LevelConfig{
		Levels:  []core.LevelDef{{ID: 0, Name: "public"}, {ID: 1, Name: "internal"}, {ID: 2, Name: "restricted"}, {ID: 3, Name: "secret"}},
		Default: 1, KeyDefault: 1,
	}
	fc.commitMain("policy", ada(), t0.Add(9*time.Minute), map[string]*string{"/kb/" + core.HumPolicyFile: ptr("rules: [{prefix: secret/, level: 2}]\n")})
	remote = bareRemote(t)
	b := newBridge(t, fc)
	res, err = b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	requireExportRefused(t, err, 1, "secret", "policy")
	requireNothingWritten(t, fc, res, remote)

	// With export_max_level 2 it is exported. The level config has a level
	// 3 the repo does not use; the caller need not reach it.
	fc.repos["kb"].ExportMaxLevel = lvl(2)
	res, err = b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	if err != nil || res.CommitsWritten != 4 || !res.Pushed {
		t.Fatalf("caller at 2 within the limit: %+v %v", res, err)
	}
	// The same repo with a caller at 1 is refused: a file under
	// /kb/secret/ would be hidden from it.
	fc.commitMain("more", ada(), t0.Add(10*time.Minute), map[string]*string{"/kb/more.md": ptr("more\n")})
	_, err = b.Export(context.Background(), admin, ExportRequest{Repo: "kb"})
	requireCallerRefused(t, err, 1, 2, "secret")
}

// requireCallerRefused: PATH_FORBIDDEN naming the caller's level, the level
// the policy of repo kb needs and the repo, never a path.
func requireCallerRefused(t *testing.T, err error, caller, need core.Level, hidden ...string) {
	t.Helper()
	want := "caller max_level " + strconv.Itoa(int(caller)) + " is below " + strconv.Itoa(int(need)) +
		", the highest level the policy of repo kb uses"
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.PathForbidden || !strings.Contains(ce.Message, want) {
		t.Fatalf("export error %v, want PATH_FORBIDDEN %q", err, want)
	}
	if ce.Details != nil {
		t.Fatalf("details %+v, want none", ce.Details)
	}
	for _, h := range hidden {
		if strings.Contains(ce.Message, h) {
			t.Fatalf("message %q names restricted path part %q", ce.Message, h)
		}
	}
}

// A rule above the caller added after the first check stops the export at
// the check before the push, with or without export_max_level.
func TestExportStopsWhenRuleAboveCallerAdded(t *testing.T) {
	needGit(t)
	for _, limit := range []*core.Level{nil, lvl(2)} {
		fc := newFakeCore()
		fc.hideAbove = true
		seedHistory(fc)
		fc.repos["kb"].ExportMaxLevel = limit
		remote := bareRemote(t)
		b := newBridge(t, fc)
		afterLevelCheck(t, func() { setLevel(fc, "/kb/bin/", 2) })
		res, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
		requireCallerRefused(t, err, 1, 2, "bin", "run")
		if res.Pushed || len(fc.records) != 0 {
			t.Fatalf("limit %v: stopped export still wrote: %+v, %d records", limit, res, len(fc.records))
		}
		if refs := gitIn(t, remote, nil, "", "for-each-ref"); refs != "" {
			t.Fatalf("limit %v: remote got refs: %s", limit, refs)
		}
	}
}

// kbWritten is the number of distinct /kb/ paths seedHistory adds or
// changes: README.md, docs/a.md, bin/run, link, vendor/lib,
// docs/a.md/inner.md.
const kbWritten = 6

// Levels are cached within a policy version: checking before every push
// does not ask LevelOf for every path again; a new policy version does.
func TestExportCachesLevelsPerPolicyVersion(t *testing.T) {
	needGit(t)
	for _, c := range []struct {
		name  string
		bump  bool
		calls int
	}{
		{"same policy", false, kbWritten},
		{"policy changed after the check", true, 2 * kbWritten},
	} {
		t.Run(c.name, func(t *testing.T) {
			fc := newFakeCore()
			seedHistory(fc)
			fc.repos["kb"].ExportMaxLevel = lvl(1)
			// One changeset per batch: a push and a recheck after each.
			b := New(fc, Config{WorkDir: t.TempDir(), Committer: Identity{Name: "hum", Email: "hum@noreply.example.com"}, BatchSize: 1})
			if c.bump {
				afterLevelCheck(t, func() { setLevel(fc, "/other/", 1) })
			}
			remote := bareRemote(t)
			res, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
			if err != nil {
				t.Fatal(err)
			}
			if res.CommitsWritten != 3 {
				t.Fatalf("result %+v", res)
			}
			fc.mu.Lock()
			calls := fc.levelCalls
			fc.mu.Unlock()
			if calls != c.calls {
				t.Fatalf("LevelOf called %d times, want %d", calls, c.calls)
			}
		})
	}
}

// A failure to store content at its path's level names the commit, never the
// path: the job status may be read by someone the path is hidden from.
func TestImportLevelErrorHidesPath(t *testing.T) {
	r := newTestRepo(t)
	r.write("README.md", "readme\n")
	r.write("secret/key.txt", "top secret\n")
	id := r.commit("init")

	fc := newFakeCore()
	fc.addRepo("hum")
	fc.levels["/hum/secret/"] = 2
	fc.unstorable = map[core.Level]bool{2: true}
	b := newBridge(t, fc)
	_, err := b.Import(context.Background(), levelAdmin, ImportRequest{Repo: "hum", RemoteURL: r.dir})
	if err == nil {
		t.Fatal("import with an unstorable level succeeded")
	}
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.InvalidArgument {
		t.Fatalf("error %v, want the InvalidArgument from PutBlob", err)
	}
	_, msg := jobError(err)
	for _, s := range []string{err.Error(), msg} {
		if strings.Contains(s, "secret") || strings.Contains(s, "key.txt") {
			t.Fatalf("error %q names the restricted path", s)
		}
	}
	if !strings.Contains(err.Error(), id) {
		t.Fatalf("error %q does not name commit %s", err, id)
	}
}

// requireImportWroteNothing: no blob, no legacy line, no changeset, no
// git_map row, no cutover.
func requireImportWroteNothing(t *testing.T, fc *fakeCore, repo string, res ImportResult) {
	t.Helper()
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if res.CommitsImported != 0 || fc.appendCalls != 0 || len(fc.blobs) != 0 || len(fc.blobLevels) != 0 ||
		fc.lines["legacy/"+repo] != nil || len(fc.gitmap) != 0 || fc.repos[repo].CutoverSeq != 0 {
		t.Fatalf("refused import still wrote: %+v, %d appends, %d blobs, legacy %v, %d git_map rows",
			res, fc.appendCalls, len(fc.blobs), fc.lines["legacy/"+repo] != nil, len(fc.gitmap))
	}
}

// An import stores every file at its path's level and then verifies each
// tree by reading it back as the caller, and reads hide paths above the
// caller's max_level (K-3, hideAbove here). A caller at 1 importing into a
// repo with a level 2 prefix would store level 2 content it cannot read and
// then fail with a misleading tree mismatch (#172 review). Like the export,
// the import needs the caller at the highest level the repo's policy uses,
// and is refused before anything is fetched or written.
func TestImportCallerLevelAgainstRepoPolicy(t *testing.T) {
	src := newTestRepo(t)
	src.write("README.md", "readme\n")
	src.write("secret/key.txt", "top secret\n")
	src.commit("init")
	levelFake := func(policy map[string]core.Level) *fakeCore {
		fc := newFakeCore()
		fc.hideAbove = true
		fc.addRepo("kb")
		for p, l := range policy {
			fc.levels[p] = l
		}
		return fc
	}

	// A level 2 prefix in the repo, caller at 1: refused, nothing written.
	fc := levelFake(map[string]core.Level{"/kb/secret/": 2})
	res, err := newBridge(t, fc).Import(context.Background(), admin, ImportRequest{Repo: "kb", RemoteURL: src.dir})
	requireCallerRefused(t, err, 1, 2, "secret", "key.txt")
	if !strings.Contains(err.Error(), "import refused: ") {
		t.Fatalf("error %q does not say the import was refused", err)
	}
	if code, _ := jobError(err); code != apierr.PathForbidden {
		t.Fatalf("job error code %s", code)
	}
	requireImportWroteNothing(t, fc, "kb", res)

	// The same repo with a caller at 2: imported, trees verified.
	fc = levelFake(map[string]core.Level{"/kb/secret/": 2})
	res, err = newBridge(t, fc).Import(context.Background(), levelAdmin, ImportRequest{Repo: "kb", RemoteURL: src.dir})
	if err != nil || res.CommitsImported != 1 || res.TreeMismatches != 0 {
		t.Fatalf("caller at 2: %+v %v", res, err)
	}
	if got := levelsOf(fc, "top secret\n"); !sameLevels(got, 2) {
		t.Fatalf("restricted content stored at %v", got)
	}

	// Another repo's level 2 prefix does not count: a caller at 1 imports a
	// repo with no policy (the default deployment).
	fc = levelFake(map[string]core.Level{"/other/secret/": 2})
	res, err = newBridge(t, fc).Import(context.Background(), admin, ImportRequest{Repo: "kb", RemoteURL: src.dir})
	if err != nil || res.CommitsImported != 1 || res.TreeMismatches != 0 {
		t.Fatalf("no policy, caller at 1: %+v %v", res, err)
	}
}

// Session keys are refused imports and exports, queued or run directly: a
// session key's reads also hide files by the agent condition of a rule
// (13.3), which the bridge cannot check, so the export would leave them out
// and the import would report a tree mismatch (#172 review).
func TestBridgeRefusesSessionKeys(t *testing.T) {
	needGit(t)
	src := newTestRepo(t)
	src.write("README.md", "readme\n")
	src.commit("init")
	session := levelAdmin
	session.KeyID = "k_session"
	session.Kind = core.KeySession
	session.ActorKind = core.ActorAgent
	session.AgentSession = "s_1"
	wantOpForbidden := func(what string, err error) {
		t.Helper()
		var ce *core.Error
		if !errors.As(err, &ce) || ce.Code != apierr.OpForbidden || !strings.Contains(ce.Message, "session keys") {
			t.Fatalf("%s: error %v, want OP_FORBIDDEN for session keys", what, err)
		}
	}

	fc := newFakeCore()
	seedHistory(fc)
	fc.addRepo("hum")
	store := NewMemJobStore()
	r := newRunner(t, fc, store)
	ctx := context.Background()
	_, err := r.StartExport(ctx, session, "kb", ExportParams{})
	wantOpForbidden("StartExport", err)
	_, err = r.StartImport(ctx, session, "hum", ImportParams{RemoteURL: src.dir})
	wantOpForbidden("StartImport", err)
	if len(store.jobs) != 0 {
		t.Fatalf("queued %d jobs", len(store.jobs))
	}

	remote := bareRemote(t)
	res, err := r.bridge.Export(ctx, session, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	wantOpForbidden("Bridge.Export", err)
	if res.Pushed || res.CommitsWritten != 0 || len(fc.records) != 0 {
		t.Fatalf("refused export still wrote: %+v, %d records", res, len(fc.records))
	}
	if refs := gitIn(t, remote, nil, "", "for-each-ref"); refs != "" {
		t.Fatalf("remote got refs: %s", refs)
	}
	blobs := len(fc.blobs)
	ires, err := r.bridge.Import(ctx, session, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	wantOpForbidden("Bridge.Import", err)
	if ires.CommitsImported != 0 || fc.appendCalls != 0 || len(fc.blobs) != blobs || fc.lines["legacy/hum"] != nil {
		t.Fatalf("refused import still wrote: %+v, %d appends", ires, fc.appendCalls)
	}

	// The same key as a person key goes through.
	person := session
	person.Kind = core.KeyPerson
	person.ActorKind = core.ActorHuman
	person.AgentSession = ""
	if res, err := r.bridge.Export(ctx, person, ExportRequest{Repo: "kb", Push: true, Remote: remote}); err != nil || !res.Pushed {
		t.Fatalf("person export %+v %v", res, err)
	}
	if res, err := r.bridge.Import(ctx, person, ImportRequest{Repo: "hum", RemoteURL: src.dir}); err != nil || res.CommitsImported != 1 {
		t.Fatalf("person import %+v %v", res, err)
	}
}
