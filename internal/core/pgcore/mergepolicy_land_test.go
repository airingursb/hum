package pgcore

import (
	"slices"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// What lands on main as .hum/policy.yaml is exactly what the merge compiled
// into policy_sets / policy_rules (K-1 review): the file is never
// auto-merged, a draft whose copy equals its base changes no policy, and
// the file may come from a write, copy_from, Resolve or a rebase.

const (
	policyP0     = "classification: internal\nrules:\n  - prefix: /kb/vault/\n    classification: vault\n"
	policySecret = "  - prefix: /kb/secret/\n    classification: restricted\n"
	policyAgent  = "  - prefix: /kb/agent/\n    agent_read: deny\n"
	policyLow    = "  - prefix: /kb/low/\n    classification: vault\n"
)

// tableRules is the rule prefixes and levels the policy tables hold for kb
// at the policy head, by prefix.
func (p *policyEnv) tableRules() map[string]string {
	p.t.Helper()
	rows, err := p.pool.Query(p.ctx, `SELECT r.prefix, COALESCE(r.level::text, '-'), r.agent_read FROM policy_rules r
	  JOIN policy_head h ON true WHERE r.source_seq = (SELECT max(source_seq) FROM policy_sets WHERE source_seq <= h.version)`)
	must(p.t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var pfx, l string
		var a int16
		must(p.t, rows.Scan(&pfx, &l, &a))
		out[pfx] = l + "/" + string(rune('0'+a))
	}
	must(p.t, rows.Err())
	return out
}

// headFileSum is policy_sets.file_sha256 of the set at the policy head.
func (p *policyEnv) headFileSum() []byte {
	p.t.Helper()
	var sum []byte
	must(p.t, p.pool.QueryRow(p.ctx, `SELECT file_sha256 FROM policy_sets WHERE source_seq = (SELECT version FROM policy_head)`).Scan(&sum))
	return sum
}

func wantPolicyConflict(t *testing.T, err error) {
	t.Helper()
	ce := wantCode(t, err, apierr.MergeConflict)
	det, ok := ce.Details.(*core.ConflictDetails)
	if !ok || len(det.Conflicts) != 1 {
		t.Fatalf("details %+v", ce.Details)
	}
	if cf := det.Conflicts[0]; cf.Path != policyPath || cf.Kind != core.ConflictBothModified || cf.Strategy != core.StrategyNone {
		t.Fatalf("conflict %+v", cf)
	}
}

// Main changes the file after the draft opened, the draft changes another
// part of it: both only append, which the text strategy would merge. The
// merge reports a conflict instead, the tables keep main's file, and once
// the draft resolves it the merge compiles exactly the resolved text.
func TestPolicyFileNeverAutoMerged(t *testing.T) {
	p := newPolicyEnv(t)
	_, err := p.mergePolicyFile(p.a3, policyP0)
	must(t, err)
	d := p.open(p.a3, "agent rule")
	w := p.write(p.a3, d.Draft.ID, 0, modify(policyPath, h(policyP0), policyP0+policyAgent), put("/kb/docs/n.md", "n\n"))
	m1, err := p.mergePolicyFile(p.a3, policyP0+policySecret) // main makes /kb/secret/ restricted
	must(t, err)

	_, err = p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	wantPolicyConflict(t, err)
	if p.policyHead() != m1.Seq {
		t.Fatalf("policy head %d, want %d", p.policyHead(), m1.Seq)
	}
	if got := p.tableRules(); got["/kb/secret/"] != "2/0" || got["/kb/agent/"] != "" {
		t.Fatalf("tables after the conflict %v", got)
	}

	resolved := policyP0 + policySecret + policyAgent
	g, err := p.svc.GetDraft(p.ctx, p.a3, d.Draft.ID)
	must(t, err)
	r, err := p.svc.Resolve(p.ctx, p.a3, core.ResolveRequest{DraftID: d.Draft.ID, ExpectedRev: g.Rev,
		Resolutions: []core.Resolution{{Path: policyPath, Take: core.TakeContent, Content: []byte(resolved)}}})
	must(t, err)
	m, err := p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: d.Draft.ID, Rev: r.Rev})
	must(t, err)
	if f := p.read(p.a3, "main", policyPath); string(f.Content) != resolved {
		t.Fatalf("main's file %q", f.Content)
	}
	sum := h(resolved)
	if p.policyHead() != m.Seq || !slices.Equal(p.headFileSum(), sum[:]) {
		t.Fatalf("policy head %d (merge %d), file sum %x", p.policyHead(), m.Seq, p.headFileSum())
	}
	if got := p.tableRules(); len(got) != 3 || got["/kb/vault/"] != "3/0" || got["/kb/secret/"] != "2/0" || got["/kb/agent/"] != "-/3" {
		t.Fatalf("tables after the merge %v", got)
	}
}

// A draft whose copy of the file equals its base (Resolve take=target here)
// changes no policy: when main moves on, the merge lands main's file and
// must not write the draft's older copy back into the tables.
func TestPolicyOverlayEqualsBase(t *testing.T) {
	p := newPolicyEnv(t)
	_, err := p.mergePolicyFile(p.a3, policyP0)
	must(t, err)
	// the draft's owner is not admin: merging a draft that changes no
	// policy needs none
	w3 := p.leveled(3, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	d := p.open(w3, "agent rule")
	p.write(w3, d.Draft.ID, 0, modify(policyPath, h(policyP0), policyP0+policyAgent), put("/kb/docs/n.md", "n\n"))
	_, err = p.mergePolicyFile(p.a3, policyP0+policySecret)
	must(t, err)
	g, err := p.svc.GetDraft(p.ctx, w3, d.Draft.ID)
	must(t, err)
	_, err = p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: d.Draft.ID, Rev: g.Rev}) // an admin sees the conflict
	wantPolicyConflict(t, err)
	g, err = p.svc.GetDraft(p.ctx, w3, d.Draft.ID)
	must(t, err)
	r, err := p.svc.Resolve(p.ctx, w3, core.ResolveRequest{DraftID: d.Draft.ID, ExpectedRev: g.Rev,
		Resolutions: []core.Resolution{{Path: policyPath, Take: core.TakeTarget}}})
	must(t, err)
	// main moves on: /kb/low/ goes to vault
	m2, err := p.mergePolicyFile(p.a3, policyP0+policySecret+policyLow)
	must(t, err)

	m, err := p.svc.Merge(p.ctx, w3, core.MergeRequest{DraftID: d.Draft.ID, Rev: r.Rev})
	must(t, err)
	if !slices.Contains(m.Dropped, policyPath) {
		t.Fatalf("dropped %v, want the policy file", m.Dropped)
	}
	if f := p.read(p.a3, "main", policyPath); string(f.Content) != policyP0+policySecret+policyLow {
		t.Fatalf("main's file %q", f.Content)
	}
	if p.policyHead() != m2.Seq {
		t.Fatalf("policy head %d, want %d (the merge wrote a policy)", p.policyHead(), m2.Seq)
	}
	if got := p.tableRules(); got["/kb/low/"] != "3/0" || got["/kb/secret/"] != "2/0" {
		t.Fatalf("tables %v", got)
	}
}

// The landing check on its own: a planned change lands only the file it
// compiled; with none planned, the draft's or main's copy.
func TestPolicyLandsCheck(t *testing.T) {
	kb := repoRow{id: 1, name: "kb", prefix: "/kb/"}
	st := func(s string) fileState { return fileState{exists: true, blob: h(s), mode: core.ModeFile} }
	base, cur, mine := st("base"), st("main"), st("draft")
	x := decision{path: policyPath, base: base, cur: cur, mine: mine}
	planned := &mergePolicy{changes: []policyChange{{repo: kb, fileSum: ptr(h("draft"))}}}
	none := &mergePolicy{}
	for _, c := range []struct {
		name string
		mp   *mergePolicy
		out  fileState
		ok   bool
	}{
		{"planned lands the draft's", planned, mine, true},
		{"planned lands main's", planned, cur, false},
		{"planned lands a three-way result", planned, st("merged"), false},
		{"none lands main's", none, cur, true},
		{"none lands the draft's", none, mine, true},
		{"none lands a three-way result", none, st("merged"), false},
	} {
		y := x
		y.out = c.out
		err := c.mp.lands([]repoRow{kb}, []decision{y}, 1, 7)
		if c.ok && err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !c.ok {
			wantCode(t, err, apierr.RefMoved)
		}
	}
	// conflicts and other paths are not its business
	y := x
	y.out, y.conflict = st("merged"), &core.Conflict{Path: policyPath}
	must(t, planned.lands([]repoRow{kb}, []decision{y, {path: "/kb/a.md", out: st("merged")}}, 1, 7))
}
