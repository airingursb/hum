package pgcore

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Merging .hum/policy.yaml and the write-side level checks (#118 4.2, K-1;
// DECISIONS D43). Levels are levelTestConfig: 0 public, 1 internal,
// 2 restricted (concealed), 3 vault (not concealed).

const policyPath = "/kb/.hum/policy.yaml"

// policyEnv is repo kb with files under docs/, vault/, secret/ and low/, all
// at level 1 (no policy yet), and an admin key at level 3.
type policyEnv struct {
	*env
	a3 core.Caller // the admin key at max_level 3
}

func newPolicyEnv(t *testing.T) *policyEnv {
	e := newEnv(t)
	e.repo("kb")
	e.svc.levels = levelTestConfig()
	p := &policyEnv{env: e, a3: e.adminAt(3)}
	p.commit(p.a3, put("/kb/docs/a.md", "a\n"), put("/kb/vault/v.md", "v\n"), put("/kb/secret/s.md", "s\n"),
		put("/kb/low/l.md", "l\n"))
	return p
}

// mergePolicyFile commits content as /kb/.hum/policy.yaml (add or modify).
func (p *policyEnv) mergePolicyFile(c core.Caller, content string) (core.MergeResult, error) {
	p.t.Helper()
	ch := put(policyPath, content)
	if cur := p.policyBlob(); cur != nil {
		ch = modify(policyPath, *cur, content)
	}
	d, err := p.svc.OpenDraft(p.ctx, c, core.OpenDraftRequest{Title: "policy"})
	if err != nil {
		return core.MergeResult{}, err
	}
	w, err := p.svc.WriteChanges(p.ctx, c, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{ch}})
	if err != nil {
		return core.MergeResult{}, err
	}
	return p.svc.Merge(p.ctx, c, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
}

// policyBlob is the content of the policy file on main, nil when absent.
func (p *policyEnv) policyBlob() *core.Hash {
	p.t.Helper()
	f := p.read(p.a3, "main", policyPath)
	if !f.Exists {
		return nil
	}
	return &f.Blob
}

func (p *policyEnv) policyHead() int64 {
	p.t.Helper()
	var v int64
	must(p.t, p.pool.QueryRow(p.ctx, `SELECT version FROM policy_head`).Scan(&v))
	return v
}

type jobRow struct {
	prefix   string
	from, to core.Level
	seq      int64
	state    core.ReclassifyState
}

func (p *policyEnv) jobs() []jobRow {
	p.t.Helper()
	rows, err := p.pool.Query(p.ctx, `SELECT prefix, from_level, to_level, source_seq, state FROM reclassify_jobs ORDER BY source_seq, prefix`)
	must(p.t, err)
	defer rows.Close()
	var out []jobRow
	for rows.Next() {
		var j jobRow
		var f, t, s int16
		must(p.t, rows.Scan(&j.prefix, &f, &t, &j.seq, &s))
		j.from, j.to, j.state = core.Level(f), core.Level(t), core.ReclassifyState(s)
		out = append(out, j)
	}
	must(p.t, rows.Err())
	return out
}

// wantWriteForbidden checks 403 PATH_FORBIDDEN for a write on path; level
// != nil checks need_level and path_level (both level), nil that they are
// absent.
func wantWriteForbidden(t *testing.T, err error, path string, need, at *core.Level) {
	t.Helper()
	ce := wantCode(t, err, apierr.PathForbidden)
	d, ok := ce.Details.(*core.PathForbiddenDetails)
	if !ok {
		t.Fatalf("details %T, want *PathForbiddenDetails", ce.Details)
	}
	if d.Path != path || d.Need != core.OpWrite {
		t.Fatalf("details path %q need %q, want %q write", d.Path, d.Need, path)
	}
	switch {
	case need == nil && (d.NeedLevel != nil || d.PathLevel != nil):
		t.Fatalf("details carry levels %v/%v, want none (%s)", d.NeedLevel, d.PathLevel, ce.Message)
	case need != nil && (d.NeedLevel == nil || d.PathLevel == nil || *d.NeedLevel != *need || *d.PathLevel != *at):
		t.Fatalf("details levels %v/%v, want %d/%d", d.NeedLevel, d.PathLevel, *need, *at)
	}
}

const vaultPolicy = `# levels of kb
classification: internal
rules:
  - prefix: /kb/vault/
    classification: vault
  - prefix: /kb/agent/
    agent_read: deny
  - prefix: /kb/team/
    agent_read: labels
    agent_read_labels: { team: core }
`

// The happy path: the tables K-3 reads, the head, jobs, the event, the
// audit row, and reads masked by the merged policy on this instance and on
// another one sharing the database.
func TestPolicyMergeWritesTables(t *testing.T) {
	p := newPolicyEnv(t)
	m, err := p.mergePolicyFile(p.a3, vaultPolicy)
	must(t, err)
	seq := m.Seq
	if got := p.policyHead(); got != seq {
		t.Fatalf("policy_head %d, want %d", got, seq)
	}

	var def *int16
	var count int
	var sum []byte
	must(t, p.pool.QueryRow(p.ctx, `SELECT default_level, rule_count, file_sha256 FROM policy_sets WHERE source_seq = $1`, seq).
		Scan(&def, &count, &sum))
	fileSum := h(vaultPolicy)
	if def == nil || *def != 1 || count != 3 || !slices.Equal(sum, fileSum[:]) {
		t.Fatalf("policy set default %v count %d sum %x", def, count, sum)
	}
	rows, err := p.pool.Query(p.ctx, `SELECT ord, prefix, level, agent_read, agent_labels::text FROM policy_rules WHERE source_seq = $1 ORDER BY ord`, seq)
	must(t, err)
	type ruleRow struct {
		ord    int
		prefix string
		level  *int16
		agent  int16
		labels *string
	}
	var got []ruleRow
	for rows.Next() {
		var r ruleRow
		must(t, rows.Scan(&r.ord, &r.prefix, &r.level, &r.agent, &r.labels))
		got = append(got, r)
	}
	rows.Close()
	if len(got) != 3 ||
		got[0].prefix != "/kb/vault/" || got[0].level == nil || *got[0].level != 3 || got[0].agent != 0 || got[0].labels != nil ||
		got[1].prefix != "/kb/agent/" || got[1].level != nil || got[1].agent != int16(core.AgentDeny) ||
		got[2].prefix != "/kb/team/" || got[2].agent != int16(core.AgentLabels) || got[2].labels == nil || *got[2].labels != `{"team": "core"}` {
		t.Fatalf("policy rules %+v", got)
	}

	// jobs: /kb/vault/ 1 -> 3, and .hum/ follows the policy file's level
	// (the highest level the file names, D43 Q2)
	want := []jobRow{{"/kb/.hum/", 1, 3, seq, core.ReclassifyPending}, {"/kb/vault/", 1, 3, seq, core.ReclassifyPending}}
	if j := p.jobs(); !slices.Equal(j, want) {
		t.Fatalf("jobs %+v, want %+v", j, want)
	}
	var jobID string
	must(t, p.pool.QueryRow(p.ctx, `SELECT job_id FROM reclassify_jobs LIMIT 1`).Scan(&jobID))
	if len(jobID) != 28 || jobID[:2] != "j_" {
		t.Fatalf("job id %q", jobID)
	}

	// policy.changed: level or agent condition changed
	var payload []byte
	var paths []string
	must(t, p.pool.QueryRow(p.ctx, `SELECT payload, paths FROM outbox WHERE type = 'policy.changed'`).Scan(&payload, &paths))
	var ev struct {
		Repo     string   `json:"repo"`
		Seq      int64    `json:"source_seq"`
		Prefixes []string `json:"changed_prefixes"`
	}
	must(t, json.Unmarshal(payload, &ev))
	wantP := []string{"/kb/.hum/", "/kb/agent/", "/kb/team/", "/kb/vault/"}
	if ev.Repo != "kb" || ev.Seq != seq || !slices.Equal(ev.Prefixes, wantP) || !slices.Equal(paths, wantP) {
		t.Fatalf("policy.changed %s paths %v", payload, paths)
	}
	var detail string
	must(t, p.pool.QueryRow(p.ctx, `SELECT detail::text FROM audit_log WHERE action = 'policy.change' AND target = $1`, policyPath).Scan(&detail))
	var ad map[string]any
	must(t, json.Unmarshal([]byte(detail), &ad))
	if ad["changed_prefixes"] != float64(4) || ad["reclassify_jobs"] != float64(2) || ad["repo"] != "kb" {
		t.Fatalf("audit detail %s", detail)
	}

	// K-3 reads the merged policy: level, agent condition, the file itself
	r1 := p.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	_, err = p.svc.ReadFiles(p.ctx, r1, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: "/kb/vault/v.md"}}})
	wantForbidden(t, err, "/kb/vault/v.md", lv(3))
	_, err = p.svc.ReadFiles(p.ctx, r1, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: policyPath}}})
	wantForbidden(t, err, policyPath, lv(3))
	if f := p.read(r1, "main", "/kb/docs/a.md"); string(f.Content) != "a\n" {
		t.Fatalf("docs read %q", f.Content)
	}
	if f := p.read(p.a3, "main", "/kb/vault/v.md"); string(f.Content) != "v\n" {
		t.Fatalf("vault read at 3: %q", f.Content)
	}
	// the file was archived at its path's level when written (1) and again
	// at its level under the merged policy
	p.wantStored(fileSum, vaultPolicy, 1, 3)

	// another instance on the same database decides on it at once (4.6)
	lc := levelTestConfig()
	other, err := New(Config{Pool: p.pool, Objects: p.obj, Merger: &testMerger{}, Levels: &lc})
	must(t, err)
	snap, err := other.Policy(p.ctx)
	must(t, err)
	if snap.Version() != seq || snap.LevelOf("/kb/vault/x.md") != 3 || snap.LevelOf("/kb/docs/x.md") != 1 {
		t.Fatalf("other instance: version %d, vault %d", snap.Version(), snap.LevelOf("/kb/vault/x.md"))
	}
	if a, _ := snap.AgentRule("/kb/agent/x.md"); a != core.AgentDeny {
		t.Fatalf("other instance: agent rule %d", a)
	}
}

// Rewriting the file without changing what it compiles to needs no admin
// and writes nothing (13.3); a change supersedes open jobs on the same
// prefix; deleting the file is a set with no rules and no default, which
// K-3 reads as no policy.
func TestPolicyMergeChangeAndRemove(t *testing.T) {
	p := newPolicyEnv(t)
	m1, err := p.mergePolicyFile(p.a3, vaultPolicy)
	must(t, err)

	// same rules in another order, other comments: not a change, any
	// writer of the file may merge it (here a non-admin key at level 3)
	w3 := p.leveled(3, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	_, err = p.mergePolicyFile(w3, `rules:
  - prefix: /kb/team/
    agent_read_labels: { team: core }
    agent_read: labels
  - { prefix: /kb/agent/, agent_read: deny }
  - prefix: /kb/vault/
    classification: vault   # the vault
classification: internal
`)
	must(t, err)
	var sets int
	must(t, p.pool.QueryRow(p.ctx, `SELECT count(*) FROM policy_sets`).Scan(&sets))
	if sets != 1 || p.policyHead() != m1.Seq {
		t.Fatalf("formatting change wrote %d sets, head %d", sets, p.policyHead())
	}

	// vault 3 -> 2: the open job on /kb/vault/ is superseded
	m2, err := p.mergePolicyFile(p.a3, "rules:\n  - prefix: /kb/vault/\n    classification: restricted\n")
	must(t, err)
	want := []jobRow{
		{"/kb/.hum/", 1, 3, m1.Seq, core.ReclassifySuperseded},
		{"/kb/vault/", 1, 3, m1.Seq, core.ReclassifySuperseded},
		{"/kb/.hum/", 3, 2, m2.Seq, core.ReclassifyPending},
		{"/kb/vault/", 3, 2, m2.Seq, core.ReclassifyPending},
	}
	if j := p.jobs(); !slices.Equal(j, want) {
		t.Fatalf("jobs %+v, want %+v", j, want)
	}
	var finished int
	must(t, p.pool.QueryRow(p.ctx, `SELECT count(*) FROM reclassify_jobs WHERE state = 4 AND finished_at IS NOT NULL`).Scan(&finished))
	if finished != 2 {
		t.Fatalf("%d superseded jobs have finished_at", finished)
	}
	r1 := p.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	if f := p.read(r1, "main", "/kb/vault/v.md"); f.Exists {
		t.Fatal("restricted file readable at level 1") // concealed: exists false
	}

	// delete the file: no policy, vault back to the deployment default
	cur := p.policyBlob()
	m3 := p.commit(p.a3, core.Change{Path: policyPath, Op: core.OpDelete, BaseBlob: cur})
	var def *int16
	var count int
	var sum []byte
	must(t, p.pool.QueryRow(p.ctx, `SELECT default_level, rule_count, file_sha256 FROM policy_sets WHERE source_seq = $1`, m3.Seq).
		Scan(&def, &count, &sum))
	if def != nil || count != 0 || sum != nil || p.policyHead() != m3.Seq {
		t.Fatalf("removed set: default %v count %d sum %x head %d", def, count, sum, p.policyHead())
	}
	if f := p.read(r1, "main", "/kb/vault/v.md"); string(f.Content) != "v\n" {
		t.Fatalf("vault after removal: %q", f.Content)
	}
	if j := p.jobs(); len(j) != 6 || j[5] != (jobRow{"/kb/vault/", 2, 1, m3.Seq, core.ReclassifyPending}) || j[4] != (jobRow{"/kb/.hum/", 2, 1, m3.Seq, core.ReclassifyPending}) {
		t.Fatalf("jobs after removal %+v", j)
	}
}

// A file that does not parse or compile is refused at merge with
// ConfigInvalidDetails, and nothing is merged.
func TestPolicyMergeRejectsBadFile(t *testing.T) {
	p := newPolicyEnv(t)
	for _, c := range []struct {
		name, body, field, reason string
		line                      int
	}{
		{"unknown level", "rules:\n  - prefix: /kb/vault/\n    classification: top-secret\n", "rules[0].classification", "unknown_level", 3},
		{"below parent", "rules:\n  - prefix: /kb/vault/\n    classification: vault\n  - prefix: /kb/vault/x/\n    classification: internal\n",
			"rules[1].classification", "below_parent_level", 5},
		{"syntax", "rules: [\n", "", "syntax", 0},
	} {
		_, err := p.mergePolicyFile(p.a3, c.body)
		ce := wantCode(t, err, apierr.InvalidArgument)
		d, ok := ce.Details.(*core.ConfigInvalidDetails)
		if !ok || d.File != policyPath || d.Reason != c.reason || d.Field != c.field || (c.line > 0 && d.Line != c.line) {
			t.Fatalf("%s: %+v (%s)", c.name, ce.Details, ce.Message)
		}
	}
	var sets int
	must(t, p.pool.QueryRow(p.ctx, `SELECT count(*) FROM policy_sets`).Scan(&sets))
	if sets != 0 || p.policyHead() != 0 || p.policyBlob() != nil {
		t.Fatalf("a refused file left %d sets, head %d", sets, p.policyHead())
	}
}

// Changing the compiled policy needs admin (13.3, D30); an admin key also
// needs the level of the file it writes (D43 Q2: the file is at the
// highest level it names; Q4: admin does not raise the level).
func TestPolicyMergeNeedsAdmin(t *testing.T) {
	p := newPolicyEnv(t)
	w3 := p.leveled(3, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	_, err := p.mergePolicyFile(w3, vaultPolicy)
	ce := wantCode(t, err, apierr.OpForbidden)
	if d, ok := ce.Details.(*core.PathForbiddenDetails); !ok || d.Need != core.OpAdmin || d.Path != policyPath {
		t.Fatalf("details %+v", ce.Details)
	}
	_, err = p.mergePolicyFile(p.admin, vaultPolicy) // admin at level 1
	wantWriteForbidden(t, err, policyPath, lv(3), lv(3))
	if p.policyHead() != 0 {
		t.Fatalf("policy head moved to %d", p.policyHead())
	}
}

// A merge whose precheck read the policy loses when another merge changes
// it before the commit: 409 REF_MOVED; the retry checks and archives under
// the new policy (4.2 step 6, D43 Q11).
func TestPolicyHeadRace(t *testing.T) {
	p := newPolicyEnv(t)
	a := p.leveled(3, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	x := "written at 1\n"
	d := p.open(a, "x")
	w := p.write(a, d.Draft.ID, 0, put("/kb/docs/x.md", x))
	var y core.MergeResult
	p.svc.afterMergePrecheck = func() {
		p.svc.afterMergePrecheck = nil
		var err error
		y, err = p.mergePolicyFile(p.a3, "rules:\n  - prefix: /kb/docs/\n    classification: vault\n")
		must(t, err)
	}
	_, err := p.svc.Merge(p.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	ce := wantCode(t, err, apierr.RefMoved)
	if det, ok := ce.Details.(*core.RefMovedDetails); !ok || det.Ref != "main" {
		t.Fatalf("details %+v", ce.Details)
	}
	if p.policyHead() != y.Seq {
		t.Fatalf("policy head %d, want %d", p.policyHead(), y.Seq)
	}
	p.wantStored(h(x), x, 1) // the lost attempt archived under the old policy only
	m, err := p.svc.Merge(p.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	if m.Seq != y.Seq+1 {
		t.Fatalf("retry merged at %d", m.Seq)
	}
	p.wantStored(h(x), x, 1, 3)
}

// Writes are decided by policy.CanWrite (4.4): a level the key cannot
// reach is 403 PATH_FORBIDDEN, with the levels unless the level is
// concealed (D43 Q6), at open, at scope change, at write and at merge.
func TestWritesCheckLevels(t *testing.T) {
	p := newPolicyEnv(t)
	_, err := p.mergePolicyFile(p.a3, `rules:
  - prefix: /kb/vault/
    classification: vault
  - prefix: /kb/secret/
    classification: restricted
  - prefix: /kb/agent/
    agent_read: deny
`)
	must(t, err)
	rw := []core.Op{core.OpRead, core.OpWrite, core.OpMerge}
	a1 := p.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: rw})

	// open: a scope the key cannot write
	_, err = p.svc.OpenDraft(p.ctx, a1, core.OpenDraftRequest{Title: "vault", Paths: []string{"/kb/vault/"}})
	wantWriteForbidden(t, err, "/kb/vault/", lv(3), lv(3))
	_, err = p.svc.OpenDraft(p.ctx, a1, core.OpenDraftRequest{Title: "secret", Paths: []string{"/kb/secret/"}})
	wantWriteForbidden(t, err, "/kb/secret/", nil, nil)
	_, err = p.svc.OpenDraft(p.ctx, a1, core.OpenDraftRequest{Title: "secret file", Paths: []string{"/kb/secret/n.md"}})
	wantWriteForbidden(t, err, "/kb/secret/n.md", nil, nil)
	// a scope that only contains a higher directory is fine, and the draft
	// stays visible to its owner
	d := p.open(a1, "kb", "/kb/")
	if _, err := p.svc.GetDraft(p.ctx, a1, d.Draft.ID); err != nil {
		t.Fatal(err)
	}
	_, err = p.svc.SetScope(p.ctx, a1, core.ScopeRequest{DraftID: d.Draft.ID, Add: []string{"/kb/secret/x/"}})
	wantWriteForbidden(t, err, "/kb/secret/x/", nil, nil)

	// write: each path
	try := func(c core.Caller, id string, ch core.Change) error {
		_, err := p.svc.WriteChanges(p.ctx, c, core.WriteChangesRequest{DraftID: id, Changes: []core.Change{ch}})
		return err
	}
	wantWriteForbidden(t, try(a1, d.Draft.ID, put("/kb/vault/n.md", "n\n")), "/kb/vault/n.md", lv(3), lv(3))
	wantWriteForbidden(t, try(a1, d.Draft.ID, put("/kb/secret/n.md", "n\n")), "/kb/secret/n.md", nil, nil)
	wantWriteForbidden(t, try(a1, d.Draft.ID, core.Change{Path: "/kb/vault/v.md", Op: core.OpDelete, BaseBlob: ptr(h("v\n"))}),
		"/kb/vault/v.md", lv(3), lv(3))
	if g, _ := p.svc.GetDraft(p.ctx, a1, d.Draft.ID); g.Rev != 0 {
		t.Fatalf("refused writes moved the draft to rev %d", g.Rev)
	}
	must(t, try(a1, d.Draft.ID, put("/kb/docs/n.md", "n\n")))

	// a session key fails agent_read: deny on write too, without levels
	s1 := p.leveled(1, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_1", ExpiresIn: time.Hour,
		Paths: []string{"/kb/"}, Ops: rw})
	ds := p.open(s1, "agent")
	wantWriteForbidden(t, try(s1, ds.Draft.ID, put("/kb/agent/n.md", "n\n")), "/kb/agent/n.md", nil, nil)
	must(t, try(s1, ds.Draft.ID, put("/kb/docs/s.md", "s\n")))

	// merge: written at 1, then the directory goes to 3
	dm := p.open(a1, "late")
	wm := p.write(a1, dm.Draft.ID, 0, put("/kb/low/n.md", "n\n"))
	_, err = p.mergePolicyFile(p.a3, `rules:
  - prefix: /kb/vault/
    classification: vault
  - prefix: /kb/secret/
    classification: restricted
  - prefix: /kb/agent/
    agent_read: deny
  - prefix: /kb/low/
    classification: vault
`)
	must(t, err)
	// The owner can no longer see a draft on a level above its key (K-3's
	// canSeeDraft decides reads and writes on the same level), so the
	// merge answers NOT_FOUND before its own CanWrite. That CanWrite under
	// the merged policy is what refuses a policy file naming a level the
	// key lacks (TestPolicyMergeNeedsAdmin).
	_, err = p.svc.Merge(p.ctx, a1, core.MergeRequest{DraftID: dm.Draft.ID, Rev: wm.Rev})
	wantNotFound(t, err)
}

// copy_from may not move content to a lower level (Airing, K-1): refused
// in WriteChanges, in Resolve take=content, and at merge when the
// destination's level dropped after the write. Same level and lower to
// higher are allowed.
func TestCopyFromDownRefused(t *testing.T) {
	p := newPolicyEnv(t)
	policy := func(low string) string {
		return `rules:
  - prefix: /kb/vault/
    classification: vault
  - prefix: /kb/secret/
    classification: restricted
  - prefix: /kb/low/
    classification: ` + low + "\n"
	}
	_, err := p.mergePolicyFile(p.a3, policy("vault"))
	must(t, err)
	rw := []core.Op{core.OpRead, core.OpWrite, core.OpMerge}
	a := p.leveled(3, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: rw})
	cp := func(dst, src string) core.Change {
		return core.Change{Path: dst, Op: core.OpAdd, CopyFrom: &core.CopySource{Path: src, Version: "main"}}
	}
	try := func(id string, ch core.Change) (core.WriteChangesResult, error) {
		return p.svc.WriteChanges(p.ctx, a, core.WriteChangesRequest{DraftID: id, Changes: []core.Change{ch}})
	}
	d := p.open(a, "copies")
	_, err = try(d.Draft.ID, cp("/kb/docs/c.md", "/kb/vault/v.md"))
	wantWriteForbidden(t, err, "/kb/docs/c.md", lv(3), lv(1))
	_, err = try(d.Draft.ID, cp("/kb/docs/c.md", "/kb/secret/s.md"))
	wantWriteForbidden(t, err, "/kb/docs/c.md", nil, nil) // restricted is concealed: no levels
	_, err = try(d.Draft.ID, cp("/kb/secret/c.md", "/kb/vault/v.md"))
	wantWriteForbidden(t, err, "/kb/secret/c.md", nil, nil)
	// same level, and up
	w, err := try(d.Draft.ID, cp("/kb/vault/c.md", "/kb/vault/v.md"))
	must(t, err)
	w, err = p.svc.WriteChanges(p.ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: w.Rev,
		Changes: []core.Change{cp("/kb/vault/d.md", "/kb/docs/a.md"), cp("/kb/secret/d.md", "/kb/docs/a.md")}})
	must(t, err)
	_, err = p.svc.Merge(p.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	p.wantStored(h("a\n"), "a\n", 1, 2, 3)

	// resolve take=content with copy_from
	base := "r\n"
	p.commit(a, put("/kb/docs/r.md", base))
	rd := p.open(a, "resolve")
	wr := p.write(a, rd.Draft.ID, 0, modify("/kb/docs/r.md", h(base), "mine\n"))
	p.commit(a, modify("/kb/docs/r.md", h(base), "theirs\n"))
	_, err = p.svc.Merge(p.ctx, a, core.MergeRequest{DraftID: rd.Draft.ID, Rev: wr.Rev})
	wantCode(t, err, apierr.MergeConflict)
	g, err := p.svc.GetDraft(p.ctx, a, rd.Draft.ID)
	must(t, err)
	res := func(src string) (core.WriteChangesResult, error) {
		return p.svc.Resolve(p.ctx, a, core.ResolveRequest{DraftID: rd.Draft.ID, ExpectedRev: g.Rev, Resolutions: []core.Resolution{
			{Path: "/kb/docs/r.md", Take: core.TakeContent, CopyFrom: &core.CopySource{Path: src, Version: "main"}}}})
	}
	_, err = res("/kb/vault/v.md")
	wantWriteForbidden(t, err, "/kb/docs/r.md", lv(3), lv(1))
	_, err = res("/kb/docs/a.md")
	must(t, err)

	// merge-time re-check: copied at the same level, then /kb/low/ drops
	// to 1 before the merge. w.md exists at level 3 only.
	p.commit(a, put("/kb/vault/w.md", "w\n"))
	p.wantStored(h("w\n"), "w\n", 3)
	dl := p.open(a, "low")
	wl := p.write(a, dl.Draft.ID, 0, cp("/kb/low/c.md", "/kb/vault/w.md"))
	// a copy of content also held at a lower level moves nothing down: v.md
	// was written at 1 before the policy
	dv := p.open(a, "low too")
	wv := p.write(a, dv.Draft.ID, 0, cp("/kb/low/v.md", "/kb/vault/v.md"))
	_, err = p.mergePolicyFile(p.a3, policy("internal"))
	must(t, err)
	_, err = p.svc.Merge(p.ctx, a, core.MergeRequest{DraftID: dl.Draft.ID, Rev: wl.Rev})
	wantWriteForbidden(t, err, "/kb/low/c.md", lv(3), lv(1))
	p.wantStored(h("w\n"), "w\n", 3) // nothing archived at 1
	_, err = p.svc.Merge(p.ctx, a, core.MergeRequest{DraftID: dv.Draft.ID, Rev: wv.Rev})
	must(t, err)
}

// On a concealed level a session key refused by the agent condition gets
// the same message as any other concealed denial; on a level that is not
// concealed the message names the agent condition.
func TestWriteDenyAgentConcealed(t *testing.T) {
	p := newPolicyEnv(t)
	_, err := p.mergePolicyFile(p.a3, `rules:
  - prefix: /kb/secret/
    classification: restricted
    agent_read: deny
  - prefix: /kb/agent/
    agent_read: deny
`)
	must(t, err)
	s2 := p.leveled(2, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_2", ExpiresIn: time.Hour,
		Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite}})
	d := p.open(s2, "agent")
	try := func(path string) error {
		_, err := p.svc.WriteChanges(p.ctx, s2, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put(path, "n\n")}})
		return err
	}
	err = try("/kb/secret/n.md")
	wantWriteForbidden(t, err, "/kb/secret/n.md", nil, nil)
	if msg := err.(*core.Error).Message; msg != "key "+s2.KeyID+" cannot write /kb/secret/n.md" {
		t.Fatalf("concealed agent denial says %q", msg)
	}
	err = try("/kb/agent/n.md")
	wantWriteForbidden(t, err, "/kb/agent/n.md", nil, nil)
	if msg := err.(*core.Error).Message; !strings.Contains(msg, "agent_read") {
		t.Fatalf("agent denial says %q", msg)
	}
}
