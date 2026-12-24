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

// The same key with another body abandons the earlier request's in-flight
// draft: one "draft.abandon" audit row for it, reason request_changed, by
// the request that caused it, and no event. A retry with the same body
// abandons nothing.
func TestCommitRequestChangedAudit(t *testing.T) {
	for _, same := range []bool{true, false} {
		name := "same body"
		if !same {
			name = "other body"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			a := e.agent("/kb/")
			idem := commitIdem(e, "changed")
			req := core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{put("/kb/a.md", "a\n")}}
			crash := crashAt(e, commitPointWritten)
			first, err := e.svc.Commit(e.ctx, a, req)
			if !errors.Is(err, crash) {
				t.Fatalf("first: %v", err)
			}
			req.Idem = reuseIdem(e, idem)
			if !same {
				req.Message, req.Changes = "b", []core.Change{put("/kb/b.md", "b\n")}
			}
			_, err = e.svc.Commit(e.ctx, a, req)
			must(t, err)
			abandons := e.count(`SELECT count(*) FROM audit_log WHERE action = 'draft.abandon'`)
			if same {
				if abandons != 0 {
					t.Fatalf("%d draft.abandon rows for a retry with the same body", abandons)
				}
				return
			}
			if abandons != 1 {
				t.Fatalf("%d draft.abandon rows", abandons)
			}
			if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'draft.abandon' AND target = 'draft/'||$1
			    AND detail->>'draft' = $1 AND detail->>'reason' = 'request_changed' AND detail->>'to' = 'abandoned'
			    AND result = $4 AND key_id = $2 AND idem_key = $3`, first.DraftID, a.KeyID, idem.Key, int16(core.AuditOK)); n != 1 {
				t.Fatalf("the abandon row does not name the draft, reason, key and idempotency key")
			}
			if got := eventsFor(e, first.DraftID); len(got) != 0 {
				t.Fatalf("events of the abandoned draft %v", got)
			}
			if got := auditFor_(e, first.DraftID); !slices.Equal(got, []string{"draft.abandon"}) {
				t.Fatalf("audit of the abandoned draft %v", got)
			}
		})
	}
}

// Defensively, a draft found for the key that is no longer open (no exit
// of the commit leaves its columns set, so this is a hand-made row) only
// loses the link: its state stays and nothing is audited, since nothing
// was abandoned.
func TestCommitReleaseNotOpenNoAudit(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	idem := commitIdem(e, "stale")
	req := core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{put("/kb/a.md", "a\n")}}
	crash := crashAt(e, commitPointWritten)
	first, err := e.svc.Commit(e.ctx, a, req)
	if !errors.Is(err, crash) {
		t.Fatalf("first: %v", err)
	}
	_, err = e.pool.Exec(e.ctx, `UPDATE drafts SET state = 4 WHERE draft_id = $1`, first.DraftID)
	must(t, err)
	req.Idem = reuseIdem(e, idem)
	req.Message, req.Changes = "b", []core.Change{put("/kb/b.md", "b\n")}
	_, err = e.svc.Commit(e.ctx, a, req)
	must(t, err)
	if st, scope, rq := draftCols(e, first.DraftID); st != core.DraftConflicted || scope != nil || rq != nil {
		t.Fatalf("first draft state %d scope %x request %x", st, scope, rq)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'draft.abandon'`); n != 0 {
		t.Fatalf("%d draft.abandon rows for a draft that was not abandoned", n)
	}
}
