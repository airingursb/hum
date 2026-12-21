package pgcore

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// reclaimAll marks every copy of content reclaimed and deletes the objects,
// as the reclaim job would.
func (e *env) reclaimAll(content string) {
	e.t.Helper()
	gone := h(content)
	rows, err := e.pool.Query(e.ctx, `UPDATE blobs SET reclaim_after = now(), reclaimed_at = now() WHERE sha256 = $1 RETURNING level`, gone[:])
	must(e.t, err)
	var levels []int16
	for rows.Next() {
		var l int16
		must(e.t, rows.Scan(&l))
		levels = append(levels, l)
	}
	rows.Close()
	if len(levels) == 0 {
		e.t.Fatalf("no blobs row for %q", content)
	}
	for _, l := range levels {
		must(e.t, e.obj.Delete(e.ctx, blobKey(gone, l, 0)))
	}
}

// wantPrunedAt asserts 410 VERSION_PRUNED with exactly path and version in
// its details (#216): the details VERSION_PRUNED requires, not {}.
func wantPrunedAt(t *testing.T, err error, path, version string) *core.Error {
	t.Helper()
	ce := wantCode(t, err, apierr.VersionPruned)
	det, ok := ce.Details.(*core.VersionPrunedDetails)
	if !ok || det.Path != path || det.Version != version || det.OldestKept != "" || det.Pruned != (core.PrunedRange{}) {
		t.Fatalf("details %#v, want path %s version %s only", ce.Details, path, version)
	}
	return ce
}

// A draft whose own content was reclaimed cannot merge: 410 naming the path
// and the draft revision, not the internal error archiveRefs gives for
// content that was never stored.
func TestMergeReclaimedDraftContent(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	d := e.open(a, "tmp")
	w := e.write(a, d.Draft.ID, 0, put("/kb/x.md", "draft only\n"))
	e.reclaimAll("draft only\n")
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	ce := wantPrunedAt(t, err, "/kb/x.md", draftVersion(d.Draft.ID, w.Rev))
	if len(ce.Next) == 0 || ce.Next[0] != "hum draft show "+d.Draft.ID {
		t.Fatalf("next %v", ce.Next)
	}
}

// A three-way text merge whose base content was reclaimed answers 410
// naming the path and the draft's base on main.
func TestMergeReclaimedBase(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/x.md", "one\ntwo\nthree\n"))
	d := e.open(a, "mine")
	w := e.write(a, d.Draft.ID, 0, modify("/kb/x.md", h("one\ntwo\nthree\n"), "ONE\ntwo\nthree\n"))
	e.commit(a, modify("/kb/x.md", h("one\ntwo\nthree\n"), "one\ntwo\nTHREE\n"))
	e.reclaimAll("one\ntwo\nthree\n")
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	wantPrunedAt(t, err, "/kb/x.md", "main@1")
}

// .hum/merge.yaml is read to compile its rules before the merge: reclaimed,
// it answers 410 naming the file and the draft revision.
func TestMergeReclaimedMergeYAML(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	cfg := "rules:\n  - paths: [\"**/*.log\"]\n    strategy: append\n"
	d := e.open(a, "cfg")
	w := e.write(a, d.Draft.ID, 0, put("/kb/.hum/merge.yaml", cfg))
	e.reclaimAll(cfg)
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	wantPrunedAt(t, err, "/kb/.hum/merge.yaml", draftVersion(d.Draft.ID, w.Rev))
}

// .hum/policy.yaml likewise (mergepolicy.go).
func TestMergeReclaimedPolicyYAML(t *testing.T) {
	p := newPolicyEnv(t)
	content := "rules:\n  - prefix: /kb/vault/\n    classification: restricted\n"
	d, err := p.svc.OpenDraft(p.ctx, p.a3, core.OpenDraftRequest{Title: "policy"})
	must(t, err)
	w, err := p.svc.WriteChanges(p.ctx, p.a3, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put(policyPath, content)}})
	must(t, err)
	p.reclaimAll(content)
	_, err = p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	wantPrunedAt(t, err, policyPath, draftVersion(d.Draft.ID, w.Rev))
}

// An import snapshot compiles the legacy head's .hum/merge.yaml; reclaimed,
// it answers 410 naming the file and the legacy version.
func TestSnapshotReclaimedMergeYAML(t *testing.T) {
	e := newEnv(t)
	e.importChain()
	cfg := "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 3\n"
	_, err := e.svc.AppendImported(e.ctx, e.admin, e.imported("c4", []string{"c3"}, addFile("/kb/.hum/merge.yaml", e.blob(cfg), core.ModeFile)))
	must(t, err)
	e.reclaimAll(cfg)
	_, err = e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c4"), core.ImportSource{})
	wantPrunedAt(t, err, "/kb/.hum/merge.yaml", "legacy/kb@4")
}

// A stacked draft following the draft below (followStack) whose base, the
// revision of the draft below it was opened on, was reclaimed: 410 naming
// that revision.
func TestFollowStackReclaimedBase(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	ag := e.agent("/kb/")
	e.commit(ag, put("/kb/api.md", "l1\nl2\nl3\n"))
	a := e.open(ag, "below")
	A := a.Draft.ID
	e.write(ag, A, 0, modify("/kb/api.md", h("l1\nl2\nl3\n"), "L1\nl2\nl3\n"))
	b := e.stack(ag, A)
	B := b.Draft.ID
	e.write(ag, B, 0, modify("/kb/api.md", h("L1\nl2\nl3\n"), "L1\nl2\nL3\n"))
	e.write(ag, A, 1, modify("/kb/api.md", h("L1\nl2\nl3\n"), "L1\nL2\nl3\n"))
	e.reclaimAll("L1\nl2\nl3\n")
	_, err := e.svc.Rebase(e.ctx, ag, core.RebaseRequest{DraftID: B, ExpectedRev: 1})
	wantPrunedAt(t, err, "/kb/api.md", draftVersion(A, 1))
}

// The target side of a three-way merge reclaimed: 410 naming main's head.
func TestMergeReclaimedTarget(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/x.md", "one\ntwo\nthree\n"))
	d := e.open(a, "mine")
	w := e.write(a, d.Draft.ID, 0, modify("/kb/x.md", h("one\ntwo\nthree\n"), "ONE\ntwo\nthree\n"))
	e.commit(a, modify("/kb/x.md", h("one\ntwo\nthree\n"), "one\ntwo\nTHREE\n"))
	e.reclaimAll("one\ntwo\nTHREE\n")
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	wantPrunedAt(t, err, "/kb/x.md", "main@2")
}

// A rebase onto main whose target content was reclaimed: 410 naming the
// rebase target.
func TestRebaseReclaimedTarget(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/x.md", "one\ntwo\nthree\n"))
	d := e.open(a, "mine")
	e.write(a, d.Draft.ID, 0, modify("/kb/x.md", h("one\ntwo\nthree\n"), "ONE\ntwo\nthree\n"))
	e.commit(a, modify("/kb/x.md", h("one\ntwo\nthree\n"), "one\ntwo\nTHREE\n"))
	e.reclaimAll("one\ntwo\nTHREE\n")
	_, err := e.svc.Rebase(e.ctx, a, core.RebaseRequest{DraftID: d.Draft.ID, ExpectedRev: 1})
	wantPrunedAt(t, err, "/kb/x.md", "main@2")
}

// A rebase whose own draft content was reclaimed (rebase does not archive
// first, as merge does): 410 naming the draft revision.
func TestRebaseReclaimedMine(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/x.md", "one\ntwo\nthree\n"))
	d := e.open(a, "mine")
	w := e.write(a, d.Draft.ID, 0, modify("/kb/x.md", h("one\ntwo\nthree\n"), "ONE\ntwo\nthree\n"))
	e.commit(a, modify("/kb/x.md", h("one\ntwo\nthree\n"), "one\ntwo\nTHREE\n"))
	e.reclaimAll("ONE\ntwo\nthree\n")
	_, err := e.svc.Rebase(e.ctx, a, core.RebaseRequest{DraftID: d.Draft.ID, ExpectedRev: 1})
	wantPrunedAt(t, err, "/kb/x.md", draftVersion(d.Draft.ID, w.Rev))
}
