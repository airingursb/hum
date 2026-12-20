package pgcore

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// reuseIdem drops the key's idempotency record, as the 14-day GC does (or
// the API's Release after a non-final error), and reserves the same key
// again for a new request.
func (e *env) reuseIdem(c core.Caller, idem *core.Idempotency) *core.Idempotency {
	e.t.Helper()
	_, err := e.pool.Exec(e.ctx, `DELETE FROM idempotency_keys WHERE scope_hash = $1`, idem.ScopeHash)
	must(e.t, err)
	return e.commitIdem(c, idem.Key)
}

// draftCols reads what B2 is about: state and the two commit columns.
func (e *env) draftCols(id string) (state int, scope, req []byte) {
	e.t.Helper()
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT state, commit_scope, commit_request FROM drafts WHERE draft_id = $1`, id).Scan(&state, &scope, &req))
	return
}

// crashAt arms commitHook to fail once at point, as if humd had exited.
func (e *env) crashAt(point string) error {
	crash := errors.New("humd exited at " + point)
	armed := true
	e.svc.commitHook = func(p string) error {
		if p == point && armed {
			armed = false
			return crash
		}
		return nil
	}
	return crash
}

// B2: once the key's idempotency record is gone (14-day TTL), the same key
// with another body is a new commit, whatever became of the first one: it
// opens a new temporary draft and its content is what gets merged. The
// first draft is out of the commit (scope and request cleared); one left
// open in flight is abandoned, not merged.
func TestCommitKeyReusedAfterExpiry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first func(e *env, svc core.Caller, idem *core.Idempotency) string // returns the first draft id
		state core.DraftState                                              // of the first draft afterwards
		head  int64                                                        // head before the second commit
	}{
		{"merged", func(e *env, svc core.Caller, idem *core.Idempotency) string {
			return e.directCommit(svc, core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{put("/kb/a.md", "a\n")}}).DraftID
		}, core.DraftMerged, 1},
		{"unchanged", func(e *env, svc core.Caller, idem *core.Idempotency) string {
			e.commit(svc, put("/kb/a.md", "a\n"))
			r := e.directCommit(svc, core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{modify("/kb/a.md", h("a\n"), "a\n")}})
			if !r.Unchanged {
				e.t.Fatalf("first %+v", r)
			}
			return r.DraftID
		}, core.DraftMerged, 1},
		{"abandoned", func(e *env, svc core.Caller, idem *core.Idempotency) string {
			e.commit(svc, put("/kb/a.md", "a\n"))
			r, err := e.svc.Commit(e.ctx, svc, core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{modify("/kb/a.md", h("x\n"), "b\n")}})
			wantCode(e.t, err, apierr.BaseMismatch)
			return r.DraftID
		}, core.DraftAbandoned, 1},
		{"conflicted", func(e *env, svc core.Caller, idem *core.Idempotency) string {
			e.commit(svc, put("/kb/a.md", "a\n"))
			e.commit(svc, modify("/kb/a.md", h("a\n"), "b\n"))
			_, err := e.svc.Commit(e.ctx, svc, core.CommitRequest{Base: "main@1", Message: "a", Idem: idem, Changes: []core.Change{modify("/kb/a.md", h("a\n"), "c\n")}})
			return wantCode(e.t, err, apierr.MergeConflict).Details.(*core.ConflictDetails).DraftID
		}, core.DraftConflicted, 2},
		{"open after write", func(e *env, svc core.Caller, idem *core.Idempotency) string {
			crash := e.crashAt(commitPointWritten)
			r, err := e.svc.Commit(e.ctx, svc, core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{put("/kb/a.md", "a\n")}})
			if !errors.Is(err, crash) {
				e.t.Fatalf("first: %v", err)
			}
			return r.DraftID
		}, core.DraftAbandoned, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			svc := e.agent("/kb/")
			idem := e.commitIdem(svc, "reused")
			first := tc.first(e, svc, idem)
			if first == "" || e.head() != tc.head {
				t.Fatalf("first draft %q, head %d", first, e.head())
			}

			idem = e.reuseIdem(svc, idem)
			r := e.directCommit(svc, core.CommitRequest{Message: "b", Idem: idem, Changes: []core.Change{put("/kb/b.md", "b\n")}})
			if r.DraftID == first || r.Seq != tc.head+1 || r.Unchanged {
				t.Fatalf("second %+v, first draft %s", r, first)
			}
			if got := e.read(svc, "main", "/kb/b.md"); string(got.Content) != "b\n" {
				t.Fatalf("b.md %q", got.Content)
			}
			cs, err := e.svc.Changeset(e.ctx, svc, "main", r.Seq)
			must(t, err)
			if cs.Message != "b" || cs.DraftID != r.DraftID || cs.FileCount != 1 {
				t.Fatalf("changeset %+v", cs)
			}
			if st, scope, req := e.draftCols(first); core.DraftState(st) != tc.state || scope != nil || req != nil {
				t.Fatalf("first draft state %d scope %x request %x", st, scope, req)
			}
			if st, scope, req := e.draftCols(r.DraftID); core.DraftState(st) != core.DraftMerged || scope != nil || req != nil {
				t.Fatalf("second draft state %d scope %x request %x", st, scope, req)
			}
			if tc.name == "open after write" && e.count(`SELECT count(*) FROM changeset_files`) != 1 {
				// a.md of the first request must not have been merged
				t.Fatalf("%d changeset files", e.count(`SELECT count(*) FROM changeset_files`))
			}
			if st, status, _ := e.idemRow(idem); st != 2 || status != 200 {
				t.Fatalf("idem row %d %d", st, status)
			}
		})
	}
}

// B2: after a non-final error the API releases the key's record; the next
// request with the key and the same body resumes the temporary draft, one
// with another body opens a new draft and the old one is abandoned.
func TestCommitKeyReleased(t *testing.T) {
	for _, same := range []bool{true, false} {
		name := "same body"
		if !same {
			name = "other body"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			svc := e.agent("/kb/")
			idem := e.commitIdem(svc, "released")
			req := core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{put("/kb/a.md", "a\n")}}
			crash := e.crashAt(commitPointOpened)
			first, err := e.svc.Commit(e.ctx, svc, req)
			if !errors.Is(err, crash) || first.DraftID == "" {
				t.Fatalf("first: %+v %v", first, err)
			}
			req.Idem = e.reuseIdem(svc, idem)
			if !same {
				req.Message, req.Changes = "b", []core.Change{put("/kb/b.md", "b\n")}
			}
			r := e.directCommit(svc, req)
			if (r.DraftID == first.DraftID) != same || r.Seq != 1 {
				t.Fatalf("retry %+v, first draft %s", r, first.DraftID)
			}
			wantFirst := core.DraftMerged
			if !same {
				wantFirst = core.DraftAbandoned
				if n := e.count(`SELECT count(*) FROM changeset_files`); n != 1 {
					t.Fatalf("%d changeset files: a.md of the released request was merged too", n)
				}
				if got := e.read(svc, "main", "/kb/b.md"); string(got.Content) != "b\n" {
					t.Fatalf("b.md %q", got.Content)
				}
			}
			if st, scope, rq := e.draftCols(first.DraftID); core.DraftState(st) != wantFirst || scope != nil || rq != nil {
				t.Fatalf("first draft state %d scope %x request %x", st, scope, rq)
			}
			if got := e.eventTypes(first.DraftID); !same && len(got) != 0 {
				t.Fatalf("events of the let-go draft %v", got)
			}
		})
	}
}

// S1: a second attempt with the same key (it took over the lease) runs the
// whole commit while the first is stopped at a point. The first then
// answers the non-final IDEM_IN_PROGRESS and leaves the draft as the second
// left it: merged once, not abandoned.
func TestCommitConcurrentSameKey(t *testing.T) {
	for _, point := range []string{commitPointOpened, commitPointWritten, commitPointMerge} {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			svc := e.agent("/kb/")
			idem := e.commitIdem(svc, "race-"+point)
			req := core.CommitRequest{Message: "race", Idem: idem, Changes: []core.Change{put("/kb/r.md", "r\n")}}

			var mu sync.Mutex
			held := false
			reached, release := make(chan struct{}), make(chan struct{})
			e.svc.commitHook = func(p string) error {
				if p != point {
					return nil
				}
				mu.Lock()
				first := !held
				held = true
				mu.Unlock()
				if first {
					close(reached)
					<-release
				}
				return nil
			}
			type out struct {
				r   core.CommitResult
				err error
			}
			done := make(chan out, 1)
			go func() {
				r, err := e.svc.Commit(e.ctx, svc, req)
				done <- out{r, err}
			}()
			select {
			case <-reached:
			case <-time.After(time.Minute):
				t.Fatal("first attempt did not reach " + point)
			}
			second := e.directCommit(svc, req)
			close(release)
			a := <-done
			wantCode(t, a.err, apierr.IdemInProgress)
			if a.r.DraftID != second.DraftID {
				t.Fatalf("attempts used drafts %s and %s", a.r.DraftID, second.DraftID)
			}
			if st, _, _ := e.draftCols(second.DraftID); core.DraftState(st) != core.DraftMerged {
				t.Fatalf("draft state %d, want merged", st)
			}
			if e.head() != 1 || e.count(`SELECT count(*) FROM drafts`) != 1 || e.count(`SELECT count(*) FROM drafts WHERE state = 6`) != 0 {
				t.Fatalf("head %d", e.head())
			}
			if st, status, _ := e.idemRow(idem); st != 2 || status != 200 {
				t.Fatalf("idem row %d %d", st, status)
			}
		})
	}
}

// S1: two attempts with the same key both find no draft; the second inserts
// first, so the first one's insert hits drafts_commit_scope, reads the
// second one's draft back and finishes the commit on it. The second, held
// after opening, then answers IDEM_IN_PROGRESS without abandoning the draft.
func TestCommitConcurrentOpen(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	svc := e.agent("/kb/")
	idem := e.commitIdem(svc, "race-open")
	req := core.CommitRequest{Message: "race", Idem: idem, Changes: []core.Change{put("/kb/r.md", "r\n")}}

	var mu sync.Mutex
	calls := map[string]int{}
	aOpening, releaseA := make(chan struct{}), make(chan struct{})
	bOpened, releaseB := make(chan struct{}), make(chan struct{})
	e.svc.commitHook = func(p string) error {
		mu.Lock()
		calls[p]++
		n := calls[p]
		mu.Unlock()
		switch {
		case p == commitPointOpening && n == 1: // A: found nothing, hold before the insert
			close(aOpening)
			<-releaseA
		case p == commitPointOpened && n == 1: // B: inserted, hold
			close(bOpened)
			<-releaseB
		}
		return nil
	}
	type out struct {
		r   core.CommitResult
		err error
	}
	da, db := make(chan out, 1), make(chan out, 1)
	go func() {
		r, err := e.svc.Commit(e.ctx, svc, req)
		da <- out{r, err}
	}()
	wait := func(ch chan struct{}, what string) {
		select {
		case <-ch:
		case <-time.After(time.Minute):
			t.Fatal(what)
		}
	}
	wait(aOpening, "A did not reach opening")
	go func() {
		r, err := e.svc.Commit(e.ctx, svc, req)
		db <- out{r, err}
	}()
	wait(bOpened, "B did not open its draft")
	close(releaseA)
	a := <-da
	if a.err != nil || a.r.Seq != 1 {
		t.Fatalf("A: %+v %v", a.r, a.err)
	}
	close(releaseB)
	b := <-db
	wantCode(t, b.err, apierr.IdemInProgress)
	if a.r.DraftID != b.r.DraftID {
		t.Fatalf("A used %s, B opened %s", a.r.DraftID, b.r.DraftID)
	}
	if st, _, _ := e.draftCols(a.r.DraftID); core.DraftState(st) != core.DraftMerged {
		t.Fatalf("draft state %d", st)
	}
	if e.head() != 1 || e.count(`SELECT count(*) FROM drafts`) != 1 {
		t.Fatalf("head %d, %d drafts", e.head(), e.count(`SELECT count(*) FROM drafts`))
	}
}

// S2: while the commit is in flight (stopped after open, or after write)
// its temporary draft is not in the default list, not an active change, and
// its expiry sends no draft.state_changed. Expiry lets go of the key's
// scope, so the retry opens a new draft and finishes.
func TestCommitInFlightHidden(t *testing.T) {
	for _, point := range []string{commitPointOpened, commitPointWritten} {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			svc := e.agent("/kb/")
			idem := e.commitIdem(svc, "hidden-"+point)
			req := core.CommitRequest{Message: "w", Idem: idem, Changes: []core.Change{put("/kb/w.md", "w\n")}}
			crash := e.crashAt(point)
			tmp, err := e.svc.Commit(e.ctx, svc, req)
			if !errors.Is(err, crash) {
				t.Fatalf("first: %v", err)
			}
			normal := e.open(svc, "normal")
			e.write(svc, normal.Draft.ID, 0, put("/kb/w.md", "n\n"))

			p, err := e.svc.ListDrafts(e.ctx, svc, core.ListDraftsRequest{})
			must(t, err)
			if len(p.Drafts) != 1 || p.Drafts[0].ID != normal.Draft.ID {
				t.Fatalf("default list %+v", p.Drafts)
			}
			p, err = e.svc.ListDrafts(e.ctx, svc, core.ListDraftsRequest{Kinds: []core.DraftKind{core.DraftCommit}})
			must(t, err)
			if len(p.Drafts) != 1 || p.Drafts[0].ID != tmp.DraftID {
				t.Fatalf("kind=commit list %+v", p.Drafts)
			}
			ac, err := e.svc.ActiveChanges(e.ctx, svc, []string{"/kb/w.md", "/kb/"}, "")
			must(t, err)
			for _, a := range ac {
				if a.DraftID == tmp.DraftID {
					t.Fatalf("in-flight draft is an active change: %+v", a)
				}
			}
			if !slices.ContainsFunc(ac, func(a core.ActiveChange) bool { return a.DraftID == normal.Draft.ID }) {
				t.Fatalf("active changes %+v miss the normal draft", ac)
			}

			n, err := e.svc.ExpireDrafts(e.ctx, time.Now().Add(core.DraftTTL+24*time.Hour))
			must(t, err)
			if n != 2 {
				t.Fatalf("expired %d", n)
			}
			if got := e.eventTypes(tmp.DraftID); len(got) != 0 {
				t.Fatalf("events of the in-flight draft %v", got)
			}
			if got := e.eventTypes(normal.Draft.ID); !slices.Contains(got, string(core.EventDraftStateChanged)) {
				t.Fatalf("events of the normal draft %v", got)
			}
			if st, scope, rq := e.draftCols(tmp.DraftID); core.DraftState(st) != core.DraftExpired || scope != nil || rq != nil {
				t.Fatalf("expired draft state %d scope %x request %x", st, scope, rq)
			}
			r := e.directCommit(svc, req)
			if r.DraftID == tmp.DraftID || r.Seq != 1 {
				t.Fatalf("retry %+v", r)
			}
		})
	}
}

// S2: a kept conflicted temporary draft is the owner's: listed and an
// active change; after it is resolved it stays listed while open.
func TestCommitHandedOverListed(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	svc, other := e.agent("/kb/"), e.agent("/kb/")
	e.commit(other, put("/kb/s.md", "a\n"))
	e.commit(other, modify("/kb/s.md", h("a\n"), "b\n"))
	_, err := e.svc.Commit(e.ctx, svc, core.CommitRequest{Base: "main@1", Message: "c", Idem: e.commitIdem(svc, "kept"),
		Changes: []core.Change{modify("/kb/s.md", h("a\n"), "c\n")}})
	id := wantCode(t, err, apierr.MergeConflict).Details.(*core.ConflictDetails).DraftID
	if _, scope, rq := e.draftCols(id); scope != nil || rq != nil {
		t.Fatalf("conflicted draft keeps scope %x request %x", scope, rq)
	}
	listed := func() bool {
		p, err := e.svc.ListDrafts(e.ctx, svc, core.ListDraftsRequest{})
		must(t, err)
		return slices.ContainsFunc(p.Drafts, func(d core.Draft) bool { return d.ID == id })
	}
	if !listed() {
		t.Fatal("conflicted draft not listed")
	}
	ac, err := e.svc.ActiveChanges(e.ctx, other, []string{"/kb/s.md"}, "")
	must(t, err)
	if !slices.ContainsFunc(ac, func(a core.ActiveChange) bool { return a.DraftID == id }) {
		t.Fatalf("active changes %+v", ac)
	}
	d, err := e.svc.GetDraft(e.ctx, svc, id)
	must(t, err)
	if _, err := e.svc.Resolve(e.ctx, svc, core.ResolveRequest{DraftID: id, ExpectedRev: d.Rev,
		Resolutions: []core.Resolution{{Path: "/kb/s.md", Take: core.TakeContent, Content: []byte("b\nc\n")}}}); err != nil {
		t.Fatal(err)
	}
	if d, err = e.svc.GetDraft(e.ctx, svc, id); err != nil || d.State != core.DraftOpen {
		t.Fatalf("resolved draft %+v %v", d, err)
	}
	if !listed() {
		t.Fatal("resolved open draft not listed")
	}
}
