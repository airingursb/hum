package pgcore

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// D45: while its POST /commit is in flight, a temporary draft is written
// only by that commit. Every draft API that changes a draft answers 423
// FROZEN to anyone else, the key that opened it included, and leaves the
// draft as it was; the retry with the same key still merges it.
func TestCommitInFlightRefusesWrites(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	other := e.agent("/kb/")
	idem := commitIdem(e, "busy")
	req := core.CommitRequest{Message: "m", Idem: idem, Changes: []core.Change{put("/kb/a.md", "a\n")}}
	crash := crashAt(e, commitPointWritten)
	first, err := e.svc.Commit(e.ctx, a, req)
	if !errors.Is(err, crash) || first.DraftID == "" {
		t.Fatalf("first: %+v %v", first, err)
	}
	id := first.DraftID

	writes := []struct {
		name string
		do   func(c core.Caller) error
	}{
		{"changes", func(c core.Caller) error {
			_, err := e.svc.WriteChanges(e.ctx, c, core.WriteChangesRequest{DraftID: id, ExpectedRev: 1, Changes: []core.Change{put("/kb/x.md", "x\n")}})
			return err
		}},
		{"upload", func(c core.Caller) error {
			_, err := e.svc.Upload(e.ctx, c, id, h("u\n"), 2, strings.NewReader("u\n"))
			return err
		}},
		{"scope", func(c core.Caller) error {
			_, err := e.svc.SetScope(e.ctx, c, core.ScopeRequest{DraftID: id, ExpectedRev: 1, Add: []string{"/kb/"}})
			return err
		}},
		{"rebase", func(c core.Caller) error {
			_, err := e.svc.Rebase(e.ctx, c, core.RebaseRequest{DraftID: id, ExpectedRev: 1})
			return err
		}},
		{"resolve", func(c core.Caller) error {
			_, err := e.svc.Resolve(e.ctx, c, core.ResolveRequest{DraftID: id, ExpectedRev: 1,
				Resolutions: []core.Resolution{{Path: "/kb/a.md", Take: core.TakeDraft}}})
			return err
		}},
		{"merge", func(c core.Caller) error {
			_, err := e.svc.Merge(e.ctx, c, core.MergeRequest{DraftID: id, Rev: 1})
			return err
		}},
		{"abandon", func(c core.Caller) error {
			_, err := e.svc.Abandon(e.ctx, c, id, nil)
			return err
		}},
		{"restore", func(c core.Caller) error {
			_, err := e.svc.Restore(e.ctx, c, id, nil)
			return err
		}},
		{"stack on it", func(c core.Caller) error {
			_, err := e.svc.OpenDraft(e.ctx, c, core.OpenDraftRequest{Title: "on top", StackedOn: id})
			return err
		}},
	}
	callers := []struct {
		name string
		c    core.Caller
	}{{"opener", a}, {"other key", other}, {"admin", e.admin}}
	for _, w := range writes {
		for _, who := range callers {
			t.Run(w.name+"/"+who.name, func(t *testing.T) {
				ce := wantCode(t, w.do(who.c), apierr.Frozen)
				det, ok := ce.Details.(map[string]any)
				if !ok || det["ref"] != "draft/"+id || det["reason"] == "" {
					t.Fatalf("details %#v", ce.Details)
				}
				if !slices.Equal(ce.Next, []string{"hum draft show " + id}) {
					t.Fatalf("next %v", ce.Next)
				}
			})
		}
	}

	// nothing changed: still rev 1, open, in flight, no new draft, main not moved
	if st, scope, rq := draftCols(e, id); st != core.DraftOpen || scope == nil || rq == nil {
		t.Fatalf("draft state %d scope %x request %x", st, scope, rq)
	}
	if n := e.count(`SELECT count(*) FROM drafts`); n != 1 || head(e) != 0 {
		t.Fatalf("%d drafts, head %d", n, head(e))
	}
	if n := e.count(`SELECT count(*) FROM draft_revisions WHERE draft_id = $1`, id); n != 1 {
		t.Fatalf("%d revisions", n)
	}
	if n := e.count(`SELECT count(*) FROM uploads WHERE draft_id = $1`, id); n != 0 {
		t.Fatalf("%d uploads", n)
	}

	// the commit itself goes on: the retry merges the same draft once
	r, err := e.svc.Commit(e.ctx, a, req)
	must(t, err)
	if r.DraftID != id || r.Seq != 1 {
		t.Fatalf("retry %+v", r)
	}
}

// Once a kept conflict hands the temporary draft to its owner, the draft
// is an ordinary one: the owner resolves and submits it.
func TestCommitHandedOverResolveAndSubmit(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/a.md", "a\n"))
	e.commit(a, modify("/kb/a.md", h("a\n"), "b\n"))
	_, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Base: "main@1", Message: "c", Idem: commitIdem(e, "kept"),
		Changes: []core.Change{modify("/kb/a.md", h("a\n"), "c\n")}})
	id := wantCode(t, err, apierr.MergeConflict).Details.(*core.ConflictDetails).DraftID
	rev := e.draftRev(a, id)
	w, err := e.svc.Resolve(e.ctx, a, core.ResolveRequest{DraftID: id, ExpectedRev: rev,
		Resolutions: []core.Resolution{{Path: "/kb/a.md", Take: core.TakeContent, Content: []byte("b\nc\n")}}})
	must(t, err)
	m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: id, Rev: w.Rev})
	must(t, err)
	if m.Seq != 3 || head(e) != 3 {
		t.Fatalf("merge %+v head %d", m, head(e))
	}
	if got := string(e.read(a, "main", "/kb/a.md").Content); got != "b\nc\n" {
		t.Fatalf("a.md %q", got)
	}
}
