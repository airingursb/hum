package pgcore

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Git import does not compile /<repo>/.hum/policy.yaml into the policy
// tables yet, so an import that carries the file is refused before anything
// is written (K-1 review).

func wantImportPolicyRefused(t *testing.T, err error, what string) {
	t.Helper()
	ce := wantCode(t, err, apierr.InvalidArgument)
	for _, s := range []string{what, "not supported yet", "normal draft and merge"} {
		if !strings.Contains(ce.Message, s) {
			t.Fatalf("message %q lacks %q", ce.Message, s)
		}
	}
}

// legacyHead is the head of legacy/kb, and whether it is still frozen.
func (e *env) legacyHead() (int64, bool) {
	e.t.Helper()
	ref, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "kb")
	must(e.t, err)
	return ref.HeadSeq, ref.Frozen
}

func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	must(e.t, e.pool.QueryRow(e.ctx, sql, args...).Scan(&n))
	return n
}

func TestImportRefusesPolicyFileInCommits(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	_, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "kb")
	must(t, err)
	pol := e.blob("classification: internal\n")

	// the first commit carries the file: nothing of it is written
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c1", nil,
		addFile("/kb/a.md", e.blob("a\n"), core.ModeFile), addFile("/kb/.hum/policy.yaml", pol, core.ModeFile)))
	wantImportPolicyRefused(t, err, "commit "+shaHex(fakeSHA("c1"))+" adds or changes /kb/.hum/policy.yaml")
	if head, frozen := e.legacyHead(); head != 0 || !frozen {
		t.Fatalf("legacy head %d frozen %v after the refusal", head, frozen)
	}
	if n := e.count(`SELECT count(*) FROM paths WHERE path IN ('/kb/a.md', '/kb/.hum/policy.yaml')`); n != 0 {
		t.Fatalf("%d paths registered by a refused commit", n)
	}
	if n := e.count(`SELECT count(*) FROM git_map`) + e.count(`SELECT count(*) FROM git_commits`); n != 0 {
		t.Fatalf("%d git rows written by a refused commit", n)
	}

	// the same history without it imports
	r, err := e.svc.AppendImported(e.ctx, e.admin, e.imported("c1", nil, addFile("/kb/a.md", e.blob("a\n"), core.ModeFile)))
	must(t, err)
	if r.Seq != 1 {
		t.Fatalf("c1 %+v", r)
	}
	// a later commit that adds it is refused too; the line stays at c1
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c2", []string{"c1"},
		core.ImportedFile{Path: "/kb/a.md", Op: core.OpModify, Blob: e.blob("a2\n"), Mode: core.ModeFile},
		addFile("/kb/.hum/policy.yaml", pol, core.ModeFile)))
	wantImportPolicyRefused(t, err, "commit "+shaHex(fakeSHA("c2"))+" adds or changes /kb/.hum/policy.yaml")
	if head, _ := e.legacyHead(); head != 1 {
		t.Fatalf("legacy head %d after the refused c2", head)
	}
	if _, err := e.svc.ResolveGit(e.ctx, e.admin, "kb", shaHex(fakeSHA("c2"))); err == nil {
		t.Fatal("refused c2 is mapped")
	}
	// another repo's prefix or another .hum file is not the policy file
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c2", []string{"c1"},
		addFile("/kb/docs/.hum/policy.yaml", e.blob("x\n"), core.ModeFile), addFile("/kb/.hum/policy.yml", e.blob("y\n"), core.ModeFile)))
	must(t, err)

	snap, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c2"), core.ImportSource{})
	must(t, err)
	if f := e.read(e.admin, "main", "/kb/a.md"); string(f.Content) != "a\n" {
		t.Fatalf("a.md on main %+v", f)
	}
	if f := e.read(e.admin, "main", "/kb/.hum/policy.yaml"); f.Exists {
		t.Fatal("no policy file on main")
	}
	if snap.Seq != 1 {
		t.Fatalf("snapshot %+v", snap)
	}
}

// A legacy line that already has the file (imported before this check)
// cannot be snapshotted; deleting the file on the legacy line is allowed and
// unblocks the snapshot.
func TestImportSnapshotRefusesPolicyFile(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	_, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "kb")
	must(t, err)
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c1", nil,
		addFile("/kb/a.md", e.blob("a\n"), core.ModeFile), addFile("/kb/.hum/old.yaml", e.blob("classification: internal\n"), core.ModeFile)))
	must(t, err)
	// stand-in for a line imported before AppendImported refused the file
	_, err = e.pool.Exec(e.ctx, `UPDATE paths SET path = '/kb/.hum/policy.yaml', name = 'policy.yaml', name_fold = 'policy.yaml'
	  WHERE path = '/kb/.hum/old.yaml' AND NOT is_dir`)
	must(t, err)

	_, err = e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c1"), core.ImportSource{})
	wantImportPolicyRefused(t, err, "legacy/kb@1 has /kb/.hum/policy.yaml")
	refs, err := e.svc.Refs(e.ctx, e.admin)
	must(t, err)
	for _, ref := range refs {
		if (ref.Name == "main" && ref.HeadSeq != 0) || (ref.Name == "legacy/kb" && !ref.Frozen) {
			t.Fatalf("refused snapshot wrote %+v", ref)
		}
	}
	repos, err := e.svc.ListRepos(e.ctx, e.admin)
	must(t, err)
	if repos[0].CutoverSeq != 0 {
		t.Fatalf("cutover recorded %+v", repos[0])
	}

	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c2", []string{"c1"},
		core.ImportedFile{Path: "/kb/.hum/policy.yaml", Op: core.OpDelete}))
	must(t, err)
	snap, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c2"), core.ImportSource{})
	must(t, err)
	if snap.Seq != 1 {
		t.Fatalf("snapshot %+v", snap)
	}
}

// A policy file merged on main before the snapshot would be deleted by it
// without the policy tables following: refused, main keeps its file.
func TestImportSnapshotRefusesDroppingMainPolicy(t *testing.T) {
	p := newPolicyEnv(t)
	m, err := p.mergePolicyFile(p.a3, policyP0)
	must(t, err)
	_, err = p.svc.EnsureLegacyRef(p.ctx, p.a3, "kb")
	must(t, err)
	_, err = p.svc.AppendImported(p.ctx, p.a3, p.imported("c1", nil, addFile("/kb/docs/a.md", p.blob("git\n"), core.ModeFile)))
	must(t, err)

	_, err = p.svc.SnapshotToMain(p.ctx, p.a3, "kb", fakeSHA("c1"), core.ImportSource{})
	ce := wantCode(t, err, apierr.InvalidArgument)
	if !strings.Contains(ce.Message, "would delete /kb/.hum/policy.yaml on main") || !strings.Contains(ce.Message, "normal draft and merge") {
		t.Fatalf("message %q", ce.Message)
	}
	refs, err := p.svc.Refs(p.ctx, p.a3)
	must(t, err)
	for _, ref := range refs {
		if ref.Name == "main" && ref.HeadSeq != m.Seq {
			t.Fatalf("main moved to %d", ref.HeadSeq)
		}
	}
	if f := p.read(p.a3, "main", policyPath); string(f.Content) != policyP0 {
		t.Fatalf("policy on main %+v", f)
	}
	if p.policyHead() != m.Seq {
		t.Fatalf("policy head %d, want %d", p.policyHead(), m.Seq)
	}
}
