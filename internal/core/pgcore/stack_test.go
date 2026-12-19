package pgcore

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func (e *env) stack(c core.Caller, below string) core.OpenDraftResult {
	e.t.Helper()
	r, err := e.svc.OpenDraft(e.ctx, c, core.OpenDraftRequest{Title: "stacked on " + below, StackedOn: below})
	if err != nil {
		e.t.Fatalf("open stacked draft: %v", err)
	}
	return r
}

func (e *env) content(c core.Caller, version, path string) string {
	e.t.Helper()
	f := e.read(c, version, path)
	if !f.Exists {
		return "<missing>"
	}
	return string(f.Content)
}

func (e *env) draft(c core.Caller, id string) core.Draft {
	e.t.Helper()
	d, err := e.svc.GetDraft(e.ctx, c, id)
	must(e.t, err)
	return d
}

// 7.6: open a draft on another, follow it, wait for it, merge after it.
func TestStackedDraftOpenRebaseMerge(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	ag := e.agent("/kb/")
	e.commit(ag, put("/kb/api.md", "v1\n"), put("/kb/x.md", "x\n"))

	a := e.open(ag, "change the api")
	A := a.Draft.ID
	e.write(ag, A, 0, modify("/kb/api.md", h("v1\n"), "v2\n"), put("/kb/a-only.md", "a\n"))

	b := e.stack(ag, A)
	B := b.Draft.ID
	if b.Draft.StackedOn != A || b.Draft.StackedOnRev != 1 || b.Draft.BaseSeq != a.Draft.BaseSeq {
		t.Fatalf("stacked draft: %+v", b.Draft)
	}
	if got := e.content(ag, "draft/"+B, "/kb/api.md"); got != "v2\n" {
		t.Fatalf("stacked view does not show the draft below: %q", got)
	}
	// B builds on A's content.
	w := e.write(ag, B, 0, modify("/kb/api.md", h("v2\n"), "v2\nimpl\n"), put("/kb/impl.md", "impl\n"), modify("/kb/x.md", h("x\n"), "xB\n"))
	if w.Rev != 1 || len(w.Changed) != 3 {
		t.Fatalf("write: %+v", w)
	}
	if d := e.draft(ag, B); len(d.Files) != 3 {
		t.Fatalf("stacked draft lists only its own files: %+v", d.Files)
	}
	diff, err := e.svc.DraftDiff(e.ctx, ag, core.DraftDiffRequest{DraftID: B})
	must(t, err)
	got := map[string]bool{}
	for _, d := range diff.Entries {
		got[d.Path] = true
	}
	if len(got) != 3 || !got["/kb/api.md"] || !got["/kb/impl.md"] || !got["/kb/x.md"] || diff.From.DraftID != A {
		t.Fatalf("diff against the draft below: from=%+v %+v", diff.From, diff.Entries)
	}

	// B cannot merge before A.
	_, err = e.svc.Merge(e.ctx, ag, core.MergeRequest{DraftID: B, Rev: 1})
	ce := wantCode(t, err, apierr.StackNotReady)
	if det, ok := ce.Details.(*core.StackDetails); !ok || det.StackedOn != A || det.Below != core.DraftOpen {
		t.Fatalf("details: %+v", ce.Details)
	}

	// A moves on; rebase on B follows it (three-way, auto-merged).
	e.write(ag, A, 1, modify("/kb/api.md", h("v2\n"), "v2\nmore\n"))
	if got := e.content(ag, "draft/"+B, "/kb/api.md"); got != "v2\nimpl\n" {
		t.Fatalf("B's own row wins before following: %q", got)
	}
	_, err = e.svc.Rebase(e.ctx, ag, core.RebaseRequest{DraftID: B, ExpectedRev: 1, To: "main"})
	wantCode(t, err, apierr.InvalidArgument)
	r, err := e.svc.Rebase(e.ctx, ag, core.RebaseRequest{DraftID: B, ExpectedRev: 1})
	must(t, err)
	if r.Rev != 2 || r.State != core.DraftOpen || len(r.Changed) != 1 || len(r.AutoMerged) != 1 {
		t.Fatalf("follow: %+v", r)
	}
	if got := e.content(ag, "draft/"+B, "/kb/api.md"); got != "v2\nmore\nimpl\n" {
		t.Fatalf("after follow: %q", got)
	}
	if d := e.draft(ag, B); d.StackedOnRev != 2 {
		t.Fatalf("stacked_on_rev after follow: %d", d.StackedOnRev)
	}
	// Nothing to follow: no new revision.
	r, err = e.svc.Rebase(e.ctx, ag, core.RebaseRequest{DraftID: B, ExpectedRev: 2})
	must(t, err)
	if r.Rev != 2 {
		t.Fatalf("empty follow made a revision: %+v", r)
	}

	// A and B both change x.md; B's next write follows first and the
	// conflict shows up against draft/A.
	e.write(ag, A, 2, modify("/kb/x.md", h("x\n"), "xA\n"))
	w = e.write(ag, B, 2, put("/kb/impl2.md", "impl2\n"))
	if w.Rev != 3 || w.State != core.DraftConflicted {
		t.Fatalf("write after A moved: %+v", w)
	}
	cf, err := e.svc.Conflicts(e.ctx, ag, B)
	must(t, err)
	if len(cf.Conflicts) != 1 || cf.Conflicts[0].Path != "/kb/x.md" || cf.Against != "draft/"+A+"@r3" {
		t.Fatalf("conflicts: %+v", cf)
	}
	// Following again does not rewrite an unchanged conflict.
	w = e.write(ag, B, 3, put("/kb/impl3.md", "impl3\n"))
	if w.Rev != 4 || w.State != core.DraftConflicted {
		t.Fatalf("second write: %+v", w)
	}
	rs, err := e.svc.Resolve(e.ctx, ag, core.ResolveRequest{DraftID: B, ExpectedRev: 4, Resolutions: []core.Resolution{{Path: "/kb/x.md", Take: core.TakeDraft}}})
	must(t, err)
	if rs.State != core.DraftOpen {
		t.Fatalf("resolve: %+v", rs)
	}

	// A merges: B is moved onto main in the same transaction, then merges.
	ma, err := e.svc.Merge(e.ctx, ag, core.MergeRequest{DraftID: A, Rev: 3})
	must(t, err)
	db := e.draft(ag, B)
	if db.StackedOn != "" || db.BaseSeq != ma.Seq {
		t.Fatalf("B after A merged: stacked_on=%q base=%d (A merged at %d)", db.StackedOn, db.BaseSeq, ma.Seq)
	}
	mb, err := e.svc.Merge(e.ctx, ag, core.MergeRequest{DraftID: B, Rev: db.Rev})
	must(t, err)
	for p, want := range map[string]string{"/kb/api.md": "v2\nmore\nimpl\n", "/kb/a-only.md": "a\n", "/kb/impl.md": "impl\n", "/kb/x.md": "xB\n", "/kb/impl3.md": "impl3\n"} {
		if got := e.content(ag, "main", p); got != want {
			t.Fatalf("main@%d %s = %q, want %q", mb.Seq, p, got, want)
		}
	}
}

// 7.6: the draft below is abandoned or expires; stack depth; closed parents.
func TestStackedDraftParentGone(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	ag := e.agent("/kb/")
	e.commit(ag, put("/kb/f.md", "f\n"), put("/kb/g.md", "g\n"))

	a := e.open(ag, "below")
	A := a.Draft.ID
	e.write(ag, A, 0, modify("/kb/f.md", h("f\n"), "fA\n"), modify("/kb/g.md", h("g\n"), "gA\n"))
	B := e.stack(ag, A).Draft.ID
	e.write(ag, B, 0, modify("/kb/f.md", h("fA\n"), "fAB\n"))
	C := e.stack(ag, B).Draft.ID
	D := e.stack(ag, C).Draft.ID
	if got := e.content(ag, "draft/"+D, "/kb/f.md"); got != "fAB\n" {
		t.Fatalf("three layers down: %q", got)
	}
	_, err := e.svc.OpenDraft(e.ctx, ag, core.OpenDraftRequest{StackedOn: D})
	wantCode(t, err, apierr.InvalidArgument)

	// Abandon A: B is based on main, f.md (both changed) conflicts, g.md
	// (only A changed) goes back to main.
	_, err = e.svc.Abandon(e.ctx, ag, A, nil)
	must(t, err)
	db := e.draft(ag, B)
	if db.StackedOn != "" || db.State != core.DraftConflicted {
		t.Fatalf("B after A was abandoned: %+v", db)
	}
	cf, err := e.svc.Conflicts(e.ctx, ag, B)
	must(t, err)
	if len(cf.Conflicts) != 1 || cf.Conflicts[0].Kind != core.ConflictStackParentGone || cf.Conflicts[0].Path != "/kb/f.md" ||
		cf.Conflicts[0].Target == nil || *cf.Conflicts[0].Target != h("f\n") {
		t.Fatalf("conflicts: %+v", cf)
	}
	if got := e.content(ag, "draft/"+B, "/kb/g.md"); got != "g\n" {
		t.Fatalf("g.md should be back to main: %q", got)
	}
	if dc := e.draft(ag, C); dc.StackedOn != B {
		t.Fatalf("C stays on B: %+v", dc)
	}
	_, err = e.svc.OpenDraft(e.ctx, ag, core.OpenDraftRequest{StackedOn: A})
	wantCode(t, err, apierr.DraftClosed)

	_, err = e.svc.Resolve(e.ctx, ag, core.ResolveRequest{DraftID: B, ExpectedRev: db.Rev, Resolutions: []core.Resolution{{Path: "/kb/f.md", Take: core.TakeDraft}}})
	must(t, err)
	db = e.draft(ag, B)
	mb, err := e.svc.Merge(e.ctx, ag, core.MergeRequest{DraftID: B, Rev: db.Rev})
	must(t, err)
	if got := e.content(ag, "main", "/kb/f.md"); got != "fAB\n" {
		t.Fatalf("main f.md = %q", got)
	}
	if dc := e.draft(ag, C); dc.StackedOn != "" || dc.BaseSeq != mb.Seq {
		t.Fatalf("C after B merged: %+v", dc)
	}
	if dd := e.draft(ag, D); dd.StackedOn != C {
		t.Fatalf("D stays on C: %+v", dd)
	}

	// C expires: D, which changed nothing, is simply based on main.
	exp := e.draft(ag, C).ExpiresAt
	if _, err := e.pool.Exec(e.ctx, `UPDATE drafts SET expires_at = expires_at + interval '30 days' WHERE draft_id = $1`, D); err != nil {
		t.Fatal(err)
	}
	n, err := e.svc.ExpireDrafts(e.ctx, exp.Add(1e9))
	must(t, err)
	if n != 1 {
		t.Fatalf("expired %d drafts", n)
	}
	dd := e.draft(ag, D)
	if dd.StackedOn != "" || dd.State != core.DraftOpen || dd.BaseSeq != mb.Seq {
		t.Fatalf("D after C expired: %+v", dd)
	}
	md, err := e.svc.Merge(e.ctx, ag, core.MergeRequest{DraftID: D, Rev: dd.Rev})
	must(t, err)
	if !md.Unchanged {
		t.Fatalf("D changed nothing: %+v", md)
	}
}
