package gitbridge

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// prunedCore marks ListTree entries as reclaimed (6.13: Pruned set, no blob)
// where pruned(seq, path) says so, the way core lists a path whose history
// the retention job has reclaimed.
type prunedCore struct {
	*fakeCore
	pruned func(seq int64, path string) bool
}

func (p *prunedCore) ListTree(ctx context.Context, c core.Caller, req core.ListTreeRequest) (core.TreePage, error) {
	page, err := p.fakeCore.ListTree(ctx, c, req)
	if err != nil {
		return page, err
	}
	seq, _ := strconv.ParseInt(req.Version[strings.LastIndexByte(req.Version, '@')+1:], 10, 64)
	for i, e := range page.Entries {
		if e.Type != core.EntryDir && p.pruned(seq, req.Path+e.Name) {
			page.Entries[i].Pruned = true
			page.Entries[i].Blob = core.Hash{}
		}
	}
	return page, nil
}

func prunedFixture() *fakeCore {
	fc := newFakeCore()
	fc.addRepo("kb")
	fc.commitMain("init", ada(), t0, map[string]*string{"/kb/docs/a.md": ptr("a\n"), "/kb/state/s.json": ptr("{}\n")})
	cs2 := fc.commitMain("retention on", ada(), t0.Add(time.Minute), map[string]*string{"/kb/.hum/merge.yaml": ptr("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n    export: skip\n")})
	fc.setRetention("kb", cs2.Seq, core.RetentionRule{Ord: 1, Pattern: "state/**", KeepVersions: 1, Export: core.ExportSkip})
	fc.commitMain("state only", agent(), t0.Add(2*time.Minute), map[string]*string{"/kb/state/s.json": ptr("{\"v\":2}\n")})
	fc.commitMain("doc", ada(), t0.Add(3*time.Minute), map[string]*string{"/kb/docs/a.md": ptr("a2\n"), "/kb/state/s.json": ptr("{\"v\":3}\n")})
	return fc
}

func TestCoreTreeSkipsPrunedSkippedPath(t *testing.T) {
	fc := prunedFixture()
	pc := &prunedCore{fc, func(_ int64, p string) bool { return p == "/kb/state/s.json" }}
	skip := func(rel string) bool { return merge.MatchPath("state/**", rel) }
	tr, blobs, err := coreTree(context.Background(), pc, admin, "main@2", "/kb/", skip)
	if err != nil {
		t.Fatalf("skipped pruned path must not fail the tree: %v", err)
	}
	if _, ok := blobs["state/s.json"]; ok {
		t.Fatal("skipped path in the tree")
	}
	files := tr.Files()
	if _, ok := files["docs/a.md"]; !ok {
		t.Fatalf("docs/a.md missing: %v", files)
	}
}

func TestCoreTreeFailsOnPrunedKeptPath(t *testing.T) {
	fc := prunedFixture()
	pc := &prunedCore{fc, func(_ int64, p string) bool { return p == "/kb/docs/a.md" }}
	skip := func(rel string) bool { return merge.MatchPath("state/**", rel) }
	_, _, err := coreTree(context.Background(), pc, admin, "main@2", "/kb/", skip)
	if err == nil || !strings.Contains(err.Error(), "/kb/docs/a.md pruned at main@2") {
		t.Fatalf("want pruned error for a path the export keeps, got %v", err)
	}
	// No skip at all (import side) keeps the old behaviour too.
	pc.pruned = func(_ int64, p string) bool { return p == "/kb/state/s.json" }
	if _, _, err := coreTree(context.Background(), pc, admin, "main@2", "/kb/", nil); err == nil {
		t.Fatal("want pruned error with no skip rule")
	}
}

// TestExportRuleChangeWithPrunedSkippedPath is T16's "the rule-change version
// does not fail" (G5): state/** is skipped from seq 2 on and its history from
// there is reclaimed; the transition rebuild at main@2 and every verify must
// get past it.
func TestExportRuleChangeWithPrunedSkippedPath(t *testing.T) {
	needGit(t)
	fc := prunedFixture()
	pc := &prunedCore{fc, func(seq int64, p string) bool { return seq >= 2 && strings.HasPrefix(p, "/kb/state/") }}
	b := New(pc, Config{WorkDir: t.TempDir(), Committer: Identity{Name: "hum", Email: "hum@noreply.example.com"}, VerifyEvery: 1})
	remote := bareRemote(t)
	if _, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote}); err != nil {
		t.Fatalf("export: %v", err)
	}
	var seqs []string
	for _, r := range fc.records {
		seqs = append(seqs, strconv.FormatInt(r.Seq, 10))
	}
	if strings.Join(seqs, ",") != "1,2,4" {
		t.Fatalf("exported seqs %v", seqs)
	}
	head := Hex(fc.records[len(fc.records)-1].CommitSHA)
	if ls := gitIn(t, remote, nil, "", "ls-tree", "-r", "--name-only", head); strings.Contains(ls, "state/") {
		t.Fatalf("state exported:\n%s", ls)
	}
}

func TestExportFailsOnPrunedKeptPath(t *testing.T) {
	needGit(t)
	fc := prunedFixture()
	pc := &prunedCore{fc, func(seq int64, p string) bool { return seq == 2 && p == "/kb/docs/a.md" }}
	b := New(pc, Config{WorkDir: t.TempDir(), Committer: Identity{Name: "hum", Email: "hum@noreply.example.com"}, VerifyEvery: 1})
	_, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: bareRemote(t)})
	if err == nil || !strings.Contains(err.Error(), "/kb/docs/a.md pruned at main@2") {
		t.Fatalf("want pruned error at the rule change, got %v", err)
	}
}
