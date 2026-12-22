package pgcore

import (
	"slices"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Where .hum/policy.yaml comes from (K-1 review): copy_from, Resolve and a
// rebase bring the file in like a write, and the merge compiles exactly
// what lands; a change of agent conditions alone is a policy change.

// The file brought in by copy_from (write and Resolve) is what the merge
// compiles, with the same admin check.
func TestPolicyFileByCopyFrom(t *testing.T) {
	p := newPolicyEnv(t)
	p.commit(p.a3, put("/kb/docs/p.yaml", vaultPolicy))
	cp := core.Change{Path: policyPath, Op: core.OpAdd, CopyFrom: &core.CopySource{Path: "/kb/docs/p.yaml", Version: "main"}}

	w3 := p.leveled(3, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	d := p.open(w3, "copy")
	w := p.write(w3, d.Draft.ID, 0, cp)
	_, err := p.svc.Merge(p.ctx, w3, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	if ce := wantCode(t, err, apierr.OpForbidden); ce.Details.(*core.PathForbiddenDetails).Need != core.OpAdmin {
		t.Fatalf("details %+v", ce.Details)
	}

	da := p.open(p.a3, "copy")
	wa := p.write(p.a3, da.Draft.ID, 0, cp)
	m, err := p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: da.Draft.ID, Rev: wa.Rev})
	must(t, err)
	sum := h(vaultPolicy)
	if p.policyHead() != m.Seq || !slices.Equal(p.headFileSum(), sum[:]) {
		t.Fatalf("policy head %d (merge %d), file sum %x", p.policyHead(), m.Seq, p.headFileSum())
	}
	if got := p.tableRules(); len(got) != 3 || got["/kb/vault/"] != "3/0" {
		t.Fatalf("tables %v", got)
	}

	// Resolve take=content with copy_from
	cur := p.policyBlob()
	dr := p.open(p.a3, "resolve")
	p.write(p.a3, dr.Draft.ID, 0, modify(policyPath, *cur, vaultPolicy+policySecret))
	p.commit(p.a3, modify(policyPath, *cur, vaultPolicy+policyLow))
	g, err := p.svc.GetDraft(p.ctx, p.a3, dr.Draft.ID)
	must(t, err)
	_, err = p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: dr.Draft.ID, Rev: g.Rev})
	wantPolicyConflict(t, err)
	resolved := vaultPolicy + policyLow + policySecret
	p.commit(p.a3, put("/kb/vault/resolved.yaml", resolved))
	g, err = p.svc.GetDraft(p.ctx, p.a3, dr.Draft.ID)
	must(t, err)
	r, err := p.svc.Resolve(p.ctx, p.a3, core.ResolveRequest{DraftID: dr.Draft.ID, ExpectedRev: g.Rev, Resolutions: []core.Resolution{
		{Path: policyPath, Take: core.TakeContent, CopyFrom: &core.CopySource{Path: "/kb/vault/resolved.yaml", Version: "main"}}}})
	must(t, err)
	m, err = p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: dr.Draft.ID, Rev: r.Rev})
	must(t, err)
	sum = h(resolved)
	if p.policyHead() != m.Seq || !slices.Equal(p.headFileSum(), sum[:]) {
		t.Fatalf("policy head %d (merge %d), file sum %x", p.policyHead(), m.Seq, p.headFileSum())
	}
	if got := p.tableRules(); len(got) != 5 || got["/kb/low/"] != "3/0" || got["/kb/secret/"] != "2/0" {
		t.Fatalf("tables %v", got)
	}
}

// A rebase never auto-merges the file either: both sides changed is a
// rebase conflict; one side changed carries the draft's file, which the
// merge then compiles.
func TestPolicyFileByRebase(t *testing.T) {
	p := newPolicyEnv(t)
	_, err := p.mergePolicyFile(p.a3, policyP0)
	must(t, err)
	d := p.open(p.a3, "agent rule")
	w := p.write(p.a3, d.Draft.ID, 0, modify(policyPath, h(policyP0), policyP0+policyAgent))
	p.commit(p.a3, put("/kb/docs/other.md", "o\n")) // main moves, not the file
	r, err := p.svc.Rebase(p.ctx, p.a3, core.RebaseRequest{DraftID: d.Draft.ID, ExpectedRev: w.Rev})
	must(t, err)
	_, err = p.mergePolicyFile(p.a3, policyP0+policySecret)
	must(t, err)
	_, err = p.svc.Rebase(p.ctx, p.a3, core.RebaseRequest{DraftID: d.Draft.ID, ExpectedRev: r.Rev})
	wantPolicyConflict(t, err)

	resolved := policyP0 + policySecret + policyAgent
	g, err := p.svc.GetDraft(p.ctx, p.a3, d.Draft.ID)
	must(t, err)
	rs, err := p.svc.Resolve(p.ctx, p.a3, core.ResolveRequest{DraftID: d.Draft.ID, ExpectedRev: g.Rev,
		Resolutions: []core.Resolution{{Path: policyPath, Take: core.TakeContent, Content: []byte(resolved)}}})
	must(t, err)
	m, err := p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: d.Draft.ID, Rev: rs.Rev})
	must(t, err)
	sum := h(resolved)
	if p.policyHead() != m.Seq || !slices.Equal(p.headFileSum(), sum[:]) {
		t.Fatalf("policy head %d (merge %d), file sum %x", p.policyHead(), m.Seq, p.headFileSum())
	}
	if got := p.tableRules(); len(got) != 3 || got["/kb/secret/"] != "2/0" || got["/kb/agent/"] != "-/3" {
		t.Fatalf("tables %v", got)
	}
}

// A merge that changes only agent conditions writes a new set and moves
// the head, with policy.changed on that prefix, and no reclassify job.
func TestPolicyMergeAgentRulesOnly(t *testing.T) {
	p := newPolicyEnv(t)
	p.commit(p.a3, put("/kb/agent/x.md", "x\n"))
	m1, err := p.mergePolicyFile(p.a3, policyP0)
	must(t, err)
	jobs := len(p.jobs())
	m2, err := p.mergePolicyFile(p.a3, policyP0+policyAgent)
	must(t, err)
	if p.policyHead() != m2.Seq || m2.Seq == m1.Seq {
		t.Fatalf("policy head %d, want %d", p.policyHead(), m2.Seq)
	}
	if j := p.jobs(); len(j) != jobs {
		t.Fatalf("an agent-only change made jobs %+v", j[jobs:])
	}
	var paths []string
	must(t, p.pool.QueryRow(p.ctx, `SELECT paths FROM outbox WHERE type = 'policy.changed' AND seq = $1`, m2.Seq).Scan(&paths))
	if !slices.Equal(paths, []string{"/kb/agent/"}) {
		t.Fatalf("policy.changed paths %v", paths)
	}
	sess := p.leveled(1, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_1", ExpiresIn: time.Hour,
		Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	_, err = p.svc.ReadFiles(p.ctx, sess, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: "/kb/agent/x.md"}}})
	wantForbidden(t, err, "/kb/agent/x.md", nil)
}
