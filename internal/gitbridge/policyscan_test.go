package gitbridge

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// writeCountingCore counts every write gitbridge can make through core
// during an import, in call order.
type writeCountingCore struct {
	*fakeCore
	writes []string
}

func (w *writeCountingCore) EnsureLegacyRef(ctx context.Context, c core.Caller, repo string) (core.RefInfo, error) {
	w.writes = append(w.writes, "EnsureLegacyRef")
	return w.fakeCore.EnsureLegacyRef(ctx, c, repo)
}

func (w *writeCountingCore) PutBlob(ctx context.Context, level core.Level, size int64, body io.Reader) (core.BlobInfo, error) {
	w.writes = append(w.writes, "PutBlob")
	return w.fakeCore.PutBlob(ctx, level, size, body)
}

func (w *writeCountingCore) AppendImported(ctx context.Context, c core.Caller, req core.ImportedChangeset) (core.ChangesetRef, error) {
	w.writes = append(w.writes, "AppendImported")
	return w.fakeCore.AppendImported(ctx, c, req)
}

func (w *writeCountingCore) SnapshotToMain(ctx context.Context, c core.Caller, repo string, head core.SHA1, src core.ImportSource) (core.ChangesetRef, error) {
	w.writes = append(w.writes, "SnapshotToMain")
	return w.fakeCore.SnapshotToMain(ctx, c, repo, head, src)
}

func (w *writeCountingCore) RecordExport(ctx context.Context, rec core.ExportRecord) error {
	w.writes = append(w.writes, "RecordExport")
	return w.fakeCore.RecordExport(ctx, rec)
}

func (w *writeCountingCore) count(name string) int {
	n := 0
	for _, s := range w.writes {
		if s == name {
			n++
		}
	}
	return n
}

func newCountingCore() *writeCountingCore {
	fc := newFakeCore()
	fc.addRepo("hum")
	return &writeCountingCore{fakeCore: fc}
}

const policyYAML = "levels:\n  - path: secret/**\n    level: 3\n"

// importRefused runs an import that must be refused for the policy file and
// checks that nothing at all was written.
func importRefused(t *testing.T, src *testRepo, resume *core.SHA1) (*writeCountingCore, string) {
	t.Helper()
	cc := newCountingCore()
	b := newBridge(t, cc)
	res, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir, Resume: resume,
		Progress: func(p ImportProgress) { t.Errorf("progress reported on a refused import: %+v", p) }})
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.InvalidArgument {
		t.Fatalf("want INVALID_ARGUMENT, got %v (result %+v)", err, res)
	}
	for _, s := range []string{"/hum/.hum/policy.yaml", "git imports that carry .hum/policy.yaml are not supported yet",
		"add the policy through a normal draft and merge instead"} {
		if !strings.Contains(ce.Message, s) {
			t.Errorf("message %q lacks %q", ce.Message, s)
		}
	}
	if ce.Details != nil {
		t.Errorf("details %v, want none (as core's refusal)", ce.Details)
	}
	if len(cc.writes) != 0 {
		t.Errorf("refused import wrote to core: %v", cc.writes)
	}
	fc := cc.fakeCore
	if _, ok := fc.lines["legacy/hum"]; ok || fc.repos["hum"].LegacyRef != "" {
		t.Error("refused import created legacy/hum")
	}
	if len(fc.blobs) != 0 || len(fc.gitmap) != 0 || len(fc.sideMeta) != 0 || fc.appendCalls != 0 {
		t.Errorf("refused import left blobs %d, git_map %d, side meta %d, appends %d", len(fc.blobs), len(fc.gitmap), len(fc.sideMeta), fc.appendCalls)
	}
	if res.CommitsImported != 0 || res.LegacyRef != "" || res.SnapshotSeq != 0 {
		t.Errorf("result %+v", res)
	}
	if main := fc.lines["main"]; len(main.sets) != 0 {
		t.Errorf("refused import wrote %d changesets on main", len(main.sets))
	}
	return cc, ce.Message
}

func TestImportPolicyFirstCommitRefused(t *testing.T) {
	src := newTestRepo(t)
	src.write("README.md", "hi\n")
	src.write(".hum/policy.yaml", policyYAML)
	first := src.commit("init with policy")
	src.write("README.md", "hi again\n")
	src.commit("two")

	_, msg := importRefused(t, src, nil)
	if !strings.Contains(msg, "commit "+first+" adds or changes /hum/.hum/policy.yaml") {
		t.Fatalf("message %q does not name commit %s", msg, first)
	}
}

func TestImportPolicyNthCommitRefused(t *testing.T) {
	src := newTestRepo(t)
	for _, s := range []string{"one", "two", "three"} {
		src.write("f.txt", s+"\n")
		src.write("dir/"+s+".md", s+"\n")
		src.commit(s)
	}
	src.write(".hum/policy.yaml", policyYAML)
	bad := src.commit("add policy")
	src.write("f.txt", "five\n")
	src.commit("five")

	_, msg := importRefused(t, src, nil)
	if !strings.Contains(msg, "commit "+bad+" ") {
		t.Fatalf("message %q does not name commit %s", msg, bad)
	}
}

// The policy file only lives on a side branch: added there and removed again
// before the merge, so no first-parent diff (what core sees) has it.
func TestImportPolicyOnlyInSideBranchRefused(t *testing.T) {
	src := newTestRepo(t)
	src.write("a.txt", "a\n")
	src.commit("init")
	src.git("checkout", "-q", "-b", "side")
	src.write(".hum/policy.yaml", policyYAML)
	sideAdd := src.commit("side: add policy")
	os.RemoveAll(filepath.Join(src.dir, ".hum"))
	src.write("s.txt", "s\n")
	src.commit("side: drop policy")
	src.git("checkout", "-q", "main")
	src.write("b.txt", "b\n")
	src.commit("main work")
	gitIn(t, src.dir, nil, src.date(), "merge", "-q", "--no-ff", "-m", "Merge side", "side")
	merge := src.git("rev-parse", "HEAD")
	if strings.Contains(src.git("ls-tree", "-r", "--name-only", "HEAD"), "policy.yaml") {
		t.Fatal("setup: head has the policy file")
	}

	_, msg := importRefused(t, src, nil)
	if !strings.Contains(msg, "side commit "+sideAdd+" (merged by "+merge+") adds or changes /hum/.hum/policy.yaml") {
		t.Fatalf("message %q does not name side commit %s", msg, sideAdd)
	}
}

// historyWithPolicy: c1 adds the policy file, c2 changes it, c3 deletes it,
// c4 and c5 do not touch it.
func historyWithPolicy(t *testing.T) (*testRepo, []string) {
	src := newTestRepo(t)
	var ids []string
	src.write("a.txt", "a\n")
	src.write(".hum/policy.yaml", policyYAML)
	ids = append(ids, src.commit("c1: add policy"))
	src.write(".hum/policy.yaml", policyYAML+"  - path: x/**\n    level: 2\n")
	ids = append(ids, src.commit("c2: change policy"))
	os.RemoveAll(filepath.Join(src.dir, ".hum"))
	ids = append(ids, src.commit("c3: delete policy"))
	src.write("a.txt", "a4\n")
	ids = append(ids, src.commit("c4"))
	src.write("b.txt", "b5\n")
	ids = append(ids, src.commit("c5"))
	return src, ids
}

// Deleting the file counts too. The import resumes after c2 (as if c1, c2
// were imported before this check existed): only c3.. are scanned, and c3's
// delete is refused.
func TestImportPolicyDeleteRefused(t *testing.T) {
	src, ids := historyWithPolicy(t)
	resume := mustSHA(t, ids[1])
	_, msg := importRefused(t, src, &resume)
	if !strings.Contains(msg, "commit "+ids[2]+" deletes /hum/.hum/policy.yaml") {
		t.Fatalf("message %q does not name the delete in %s", msg, ids[2])
	}
	// A change is reported as such when resuming after c1.
	resume = mustSHA(t, ids[0])
	if _, msg = importRefused(t, src, &resume); !strings.Contains(msg, "commit "+ids[1]+" adds or changes") {
		t.Fatalf("message %q does not name the change in %s", msg, ids[1])
	}
}

// The snapshot puts the head tree on main: a resume with no commits left
// whose head has the file is refused too.
func TestImportPolicySnapshotHeadRefused(t *testing.T) {
	src := newTestRepo(t)
	src.write(".hum/policy.yaml", policyYAML)
	head := src.commit("only")
	resume := mustSHA(t, head)
	_, msg := importRefused(t, src, &resume)
	if !strings.Contains(msg, "source head "+head+" has /hum/.hum/policy.yaml") {
		t.Fatalf("message %q", msg)
	}
}

// Incremental imports scan only the new commits: from c3's tree on, c4 and
// c5 do not touch the file, while the full range hits c1.
func TestScanPolicyOnlyNewCommits(t *testing.T) {
	src, ids := historyWithPolicy(t)
	ctx := context.Background()
	g := &gitRunner{bin: "git", home: t.TempDir()}
	cat, err := g.startCatFile(ctx, src.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	// No Bridge and no core: a scan that touched core would panic.
	im := &importer{ctx: ctx, g: g, dir: src.dir, cat: cat}
	chain := make([]core.SHA1, len(ids))
	for i, s := range ids {
		chain[i] = mustSHA(t, s)
	}

	hit, err := scanPolicy(ctx, im, chain, 0, EmptyTreeSHA, map[int][]core.SHA1{})
	if err != nil || hit == nil || hit.commit != chain[0] || hit.verb != "adds" {
		t.Fatalf("full scan: %+v, %v", hit, err)
	}
	c3Tree := mustSHA(t, src.git("rev-parse", ids[2]+"^{tree}"))
	hit, err = scanPolicy(ctx, im, chain, 3, c3Tree, map[int][]core.SHA1{})
	if err != nil || hit != nil {
		t.Fatalf("scan of c4..c5: %+v, %v", hit, err)
	}
	c2Tree := mustSHA(t, src.git("rev-parse", ids[1]+"^{tree}"))
	hit, err = scanPolicy(ctx, im, chain, 2, c2Tree, map[int][]core.SHA1{})
	if err != nil || hit == nil || hit.commit != chain[2] || hit.verb != "deletes" {
		t.Fatalf("scan from c3: %+v, %v", hit, err)
	}
}

// Look-alike paths are not the policy file, and an import without it is
// written exactly as before: the scan adds no write of its own and the first
// write is the legacy ref.
func TestImportWithoutPolicyUnaffected(t *testing.T) {
	src := buildSourceRepo(t)
	src.write("docs/.hum/policy.yaml", policyYAML) // nested deeper: not the repo's
	src.write(".hum/merge.yaml", "rules: []\n")
	src.write(".hum/policy.yml", policyYAML)
	src.write("policy.yaml", policyYAML)
	src.commit("look-alikes")
	src.write(".humx/policy.yaml", policyYAML)
	src.commit("more look-alikes")

	cc := newCountingCore()
	b := newBridge(t, cc)
	res, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	if err != nil {
		t.Fatal(err)
	}
	chain := strings.Fields(src.git("rev-list", "--first-parent", "--reverse", "main"))
	if res.CommitsImported != len(chain) || res.SideCommitsMapped != 3 || res.TreeMismatches != 0 {
		t.Fatalf("result %+v, chain %d", res, len(chain))
	}
	if len(cc.writes) == 0 || cc.writes[0] != "EnsureLegacyRef" {
		t.Fatalf("first write %v, want EnsureLegacyRef", cc.writes)
	}
	// Expected PutBlob calls: one per distinct non-gitlink blob (the importer
	// caches them per level; all paths are level 1 here) plus one per gitlink
	// change.
	blobs := map[core.Hash]bool{}
	gitlinks := 0
	for _, cs := range cc.lines["legacy/hum"].sets {
		for _, f := range cs.Files {
			if f.NewBlob == nil || f.Op == core.OpChmod {
				continue
			}
			if f.NewMode == core.ModeGitlink {
				gitlinks++
			} else {
				blobs[*f.NewBlob] = true
			}
		}
	}
	want := map[string]int{"EnsureLegacyRef": 1, "AppendImported": len(chain), "SnapshotToMain": 1, "PutBlob": len(blobs) + gitlinks, "RecordExport": 0}
	for name, n := range want {
		if got := cc.count(name); got != n {
			t.Errorf("%s called %d times, want %d", name, got, n)
		}
	}
	if len(cc.writes) != 2+len(chain)+len(blobs)+gitlinks {
		t.Errorf("writes %v", cc.writes)
	}
	files, _ := cc.version("main@1")
	for _, p := range []string{"/hum/docs/.hum/policy.yaml", "/hum/.hum/merge.yaml", "/hum/.hum/policy.yml", "/hum/policy.yaml", "/hum/.humx/policy.yaml"} {
		if _, ok := files[p]; !ok {
			t.Errorf("%s missing on main after import", p)
		}
	}
}
