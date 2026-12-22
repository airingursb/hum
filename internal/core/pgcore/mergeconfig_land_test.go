package pgcore

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

const mergeYAMLPath = "/kb/.hum/merge.yaml"

// .hum/merge.yaml is compiled into merge_rules and the retention rule set
// from the draft's copy, so it is never auto-merged: main changing the file
// after the draft opened, in another place, is a conflict, and once the
// draft resolves it the merge compiles exactly the text that lands.
func TestMergeConfigNeverAutoMerged(t *testing.T) {
	p := newPolicyEnv(t)
	base := "rules:\n  - paths: [\"**/*.log\"]\n    strategy: append\n"
	mainCfg := base + "  - paths: [\"**/*.csv\"]\n    strategy: append\n"
	draftCfg := "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 3\n" + base
	p.commit(p.a3, put(mergeYAMLPath, base))

	d := p.open(p.a3, "retention")
	w := p.write(p.a3, d.Draft.ID, 0, modify(mergeYAMLPath, h(base), draftCfg))
	p.commit(p.a3, modify(mergeYAMLPath, h(base), mainCfg))

	_, err := p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	ce := wantCode(t, err, apierr.MergeConflict)
	det, ok := ce.Details.(*core.ConflictDetails)
	if !ok || len(det.Conflicts) != 1 || det.Conflicts[0].Path != mergeYAMLPath || det.Conflicts[0].Strategy != core.StrategyNone {
		t.Fatalf("details %+v", ce.Details)
	}

	resolved := "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 3\n" + mainCfg
	g, err := p.svc.GetDraft(p.ctx, p.a3, d.Draft.ID)
	must(t, err)
	r, err := p.svc.Resolve(p.ctx, p.a3, core.ResolveRequest{DraftID: d.Draft.ID, ExpectedRev: g.Rev,
		Resolutions: []core.Resolution{{Path: mergeYAMLPath, Take: core.TakeContent, Content: []byte(resolved)}}})
	must(t, err)
	m, err := p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: d.Draft.ID, Rev: r.Rev})
	must(t, err)
	if f := p.read(p.a3, "main", mergeYAMLPath); string(f.Content) != resolved {
		t.Fatalf("main's file %q", f.Content)
	}
	var n int
	must(t, p.pool.QueryRow(p.ctx, `SELECT count(*) FROM merge_rules WHERE repo_id = 1`).Scan(&n))
	if n != 2 {
		t.Fatalf("merge rules %d, want 2 (main's csv rule kept)", n)
	}
	info, err := p.svc.Retention(p.ctx, p.a3, "/kb/state/a.json", "")
	must(t, err)
	if info.Keep != "limited" || info.RuleSetSeq != m.Seq {
		t.Fatalf("retention %+v", info)
	}
}

// A draft whose copy of merge.yaml equals its base changes no rules: the
// merge lands main's newer file and must not write the older rules back.
func TestMergeConfigOverlayEqualsBase(t *testing.T) {
	p := newPolicyEnv(t)
	base := "rules:\n  - paths: [\"**/*.log\"]\n    strategy: append\n"
	mainCfg := base + "  - paths: [\"**/*.csv\"]\n    strategy: append\n"
	p.commit(p.a3, put(mergeYAMLPath, base))
	d := p.open(p.a3, "edit")
	w := p.write(p.a3, d.Draft.ID, 0, modify(mergeYAMLPath, h(base), base+"# note\n"), put("/kb/docs/n.md", "n\n"))
	p.commit(p.a3, modify(mergeYAMLPath, h(base), mainCfg))
	_, err := p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	wantCode(t, err, apierr.MergeConflict)
	g, err := p.svc.GetDraft(p.ctx, p.a3, d.Draft.ID)
	must(t, err)
	r, err := p.svc.Resolve(p.ctx, p.a3, core.ResolveRequest{DraftID: d.Draft.ID, ExpectedRev: g.Rev,
		Resolutions: []core.Resolution{{Path: mergeYAMLPath, Take: core.TakeTarget}}})
	must(t, err)
	_, err = p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: d.Draft.ID, Rev: r.Rev})
	must(t, err)
	if f := p.read(p.a3, "main", mergeYAMLPath); string(f.Content) != mainCfg {
		t.Fatalf("main's file %q", f.Content)
	}
	var n int
	must(t, p.pool.QueryRow(p.ctx, `SELECT count(*) FROM merge_rules WHERE repo_id = 1`).Scan(&n))
	if n != 2 {
		t.Fatalf("merge rules %d, want 2 (main's rules)", n)
	}
}
