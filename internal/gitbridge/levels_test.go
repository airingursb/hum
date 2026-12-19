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
	res, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	requireExportRefused(t, err, 2, "docs", "a.md", "inner")
	if res.Pushed || res.CommitsWritten != 0 || len(fc.records) != 0 {
		t.Fatalf("refused export still wrote: %+v, %d records", res, len(fc.records))
	}
	if refs := gitIn(t, remote, nil, "", "for-each-ref"); refs != "" {
		t.Fatalf("remote got refs: %s", refs)
	}
	// Without push the export is refused the same way.
	if _, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb"}); err == nil {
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
			res, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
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
	_, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb"})
	requireExportRefused(t, err, 1, "README")

	fc.repos["kb"].ExportMaxLevel = nil
	if res, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb"}); err != nil || res.CommitsWritten != 3 {
		t.Fatalf("unlimited export %+v %v", res, err)
	}
	fc.repos["kb"].ExportMaxLevel = lvl(1)
	fc.commitMain("more docs", ada(), t0.Add(10*time.Minute), map[string]*string{"/kb/bin/more": ptr("more\n")})
	res, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb"})
	if err != nil || res.CommitsWritten != 1 {
		t.Fatalf("incremental export %+v %v", res, err)
	}

	// A restricted path in the tree the next commit is built on is refused
	// even though the new changeset does not touch it.
	fc.levels["/kb/bin/"] = 2
	fc.commitMain("unrelated", ada(), t0.Add(11*time.Minute), map[string]*string{"/kb/link2": ptr("l:bin/run")})
	_, err = b.Export(context.Background(), admin, ExportRequest{Repo: "kb"})
	requireExportRefused(t, err, 2, "bin", "run", "more")
}
