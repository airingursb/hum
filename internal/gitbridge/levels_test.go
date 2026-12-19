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
	res, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: r.dir})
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

// levelAdmin is admin with a max_level that reaches every export_max_level
// these tests set, as checkLevels requires.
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
	}{
		{"at the limit", lvl(2)},
		{"no limit", nil}, // NULL export_max_level: not limited (0004)
	} {
		t.Run(c.name, func(t *testing.T) {
			fc := newFakeCore()
			seedHistory(fc)
			fc.repos["kb"].ExportMaxLevel = c.max
			fc.levels["/kb/docs/"] = 2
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

	fc.repos["kb"].ExportMaxLevel = nil
	if res, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb"}); err != nil || res.CommitsWritten != 3 {
		t.Fatalf("unlimited export %+v %v", res, err)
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

func setLevel(fc *fakeCore, prefix string, l core.Level) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.levels[prefix] = l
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

// The starting tree is listed as the caller; a caller whose max_level is
// below export_max_level might not see every restricted file, so it is
// refused before anything is listed.
func TestExportRefusedForCallerBelowExportMaxLevel(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	fc.repos["kb"].ExportMaxLevel = lvl(1)
	b := newBridge(t, fc)
	low := admin
	low.MaxLevel = 0
	_, err := b.Export(context.Background(), low, ExportRequest{Repo: "kb"})
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.PathForbidden || !strings.Contains(ce.Message, "max_level") {
		t.Fatalf("export error %v, want PATH_FORBIDDEN about max_level", err)
	}
	if len(fc.records) != 0 {
		t.Fatalf("refused export recorded %d commits", len(fc.records))
	}
	if _, err := b.Export(context.Background(), levelAdmin, ExportRequest{Repo: "kb"}); err != nil {
		t.Fatalf("caller at the limit: %v", err)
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
	_, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: r.dir})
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
