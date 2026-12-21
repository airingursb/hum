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

// Regression tests of POST /commit from comparing it with #210
// (sosonawang): which temporary draft an Idempotency-Key goes on with,
// audit rows, races and in-flight drafts. Several follow #210's tests.

// reuseIdem drops the key's idempotency record, as the API's Release after
// a retryable error does (or the TTL clean-up), and reserves the same key
// again for a new request.
func reuseIdem(e *env, idem *core.Idempotency) *core.Idempotency {
	e.t.Helper()
	_, err := e.pool.Exec(e.ctx, `DELETE FROM idempotency_keys WHERE scope_hash = $1`, idem.ScopeHash)
	must(e.t, err)
	return commitIdem(e, idem.Key)
}

// draftCols reads a draft's state and its two commit columns.
func draftCols(e *env, id string) (state core.DraftState, scope, req []byte) {
	e.t.Helper()
	var st int16
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT state, commit_scope, commit_request FROM drafts WHERE draft_id = $1`, id).Scan(&st, &scope, &req))
	return core.DraftState(st), scope, req
}

// After a retryable error the API releases the key's record. The next
// request with the key and the same body goes on with the temporary
// draft; one with another body must not merge the old content: the old
// draft is abandoned and a new one opened.
func TestCommitKeyReleased(t *testing.T) {
	for _, same := range []bool{true, false} {
		name := "same body"
		if !same {
			name = "other body"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			a := e.agent("/kb/")
			idem := commitIdem(e, "released")
			req := core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{put("/kb/a.md", "a\n")}}
			crash := crashAt(e, commitPointWritten)
			first, err := e.svc.Commit(e.ctx, a, req)
			if !errors.Is(err, crash) || first.DraftID == "" {
				t.Fatalf("first: %+v %v", first, err)
			}
			req.Idem = reuseIdem(e, idem)
			if !same {
				req.Message, req.Changes = "b", []core.Change{put("/kb/b.md", "b\n")}
			}
			r, err := e.svc.Commit(e.ctx, a, req)
			must(t, err)
			if (r.DraftID == first.DraftID) != same || r.Seq != 1 {
				t.Fatalf("retry %+v, first draft %s", r, first.DraftID)
			}
			wantFirst := core.DraftMerged
			if !same {
				wantFirst = core.DraftAbandoned
				if n := e.count(`SELECT count(*) FROM changeset_files`); n != 1 {
					t.Fatalf("%d changeset files: the released request's a.md was merged too", n)
				}
				if got := e.read(a, "main", "/kb/b.md"); string(got.Content) != "b\n" {
					t.Fatalf("b.md %q", got.Content)
				}
				if got := eventsFor(e, first.DraftID); len(got) != 0 {
					t.Fatalf("events of the let-go draft %v", got)
				}
			}
			if st, scope, rq := draftCols(e, first.DraftID); st != wantFirst || scope != nil || rq != nil {
				t.Fatalf("first draft state %d scope %x request %x", st, scope, rq)
			}
		})
	}
}

// A kept conflicted draft is its owner's: a person resolves it, and when
// the key's record is gone and the key is used again, even with the same
// body, the person's draft is not merged; a new temporary draft is.
func TestCommitResolvedDraftNotReused(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/a.md", "a\n"))
	e.commit(a, modify("/kb/a.md", h("a\n"), "b\n"))
	idem := commitIdem(e, "kept")
	req := core.CommitRequest{Base: "main@1", Message: "c", Idem: idem, Changes: []core.Change{modify("/kb/a.md", h("a\n"), "c\n")}}
	_, err := e.svc.Commit(e.ctx, a, req)
	id := wantCode(t, err, apierr.MergeConflict).Details.(*core.ConflictDetails).DraftID
	if st, scope, rq := draftCols(e, id); st != core.DraftConflicted || scope != nil || rq != nil {
		t.Fatalf("kept draft state %d scope %x request %x", st, scope, rq)
	}
	d, err := e.svc.GetDraft(e.ctx, a, id)
	must(t, err)
	_, err = e.svc.Resolve(e.ctx, a, core.ResolveRequest{DraftID: id, ExpectedRev: d.Rev,
		Resolutions: []core.Resolution{{Path: "/kb/a.md", Take: core.TakeContent, Content: []byte("b\nc\n")}}})
	must(t, err)

	req.Idem = reuseIdem(e, idem)
	_, err = e.svc.Commit(e.ctx, a, req)
	ce := wantCode(t, err, apierr.MergeConflict)
	if again := ce.Details.(*core.ConflictDetails).DraftID; again == id {
		t.Fatalf("the reused key went on with the resolved draft %s", id)
	}
	if st, _, _ := draftCols(e, id); st != core.DraftOpen || head(e) != 2 {
		t.Fatalf("resolved draft state %d, head %d", st, head(e))
	}
}

// Once the key's record is gone, the same key with another body is a new
// commit whatever became of the first one: a new temporary draft, its
// content merged; the first one is out of the commit.
func TestCommitKeyReusedAfterExpiry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first func(e *env, a core.Caller, idem *core.Idempotency) string // the first draft's id
		state core.DraftState                                            // of the first draft afterwards
		head  int64                                                      // before the second commit
	}{
		{"merged", func(e *env, a core.Caller, idem *core.Idempotency) string {
			r, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{put("/kb/a.md", "a\n")}})
			must(e.t, err)
			return r.DraftID
		}, core.DraftMerged, 1},
		{"unchanged", func(e *env, a core.Caller, idem *core.Idempotency) string {
			e.commit(a, put("/kb/a.md", "a\n"))
			r, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{modify("/kb/a.md", h("a\n"), "a\n")}})
			must(e.t, err)
			if !r.Unchanged {
				e.t.Fatalf("first %+v", r)
			}
			return r.DraftID
		}, core.DraftMerged, 1},
		{"abandoned", func(e *env, a core.Caller, idem *core.Idempotency) string {
			e.commit(a, put("/kb/a.md", "a\n"))
			r, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{modify("/kb/a.md", h("x\n"), "b\n")}})
			wantCode(e.t, err, apierr.BaseMismatch)
			return r.DraftID
		}, core.DraftAbandoned, 1},
		{"conflicted", func(e *env, a core.Caller, idem *core.Idempotency) string {
			e.commit(a, put("/kb/a.md", "a\n"))
			e.commit(a, modify("/kb/a.md", h("a\n"), "b\n"))
			_, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Base: "main@1", Message: "a", Idem: idem, Changes: []core.Change{modify("/kb/a.md", h("a\n"), "c\n")}})
			return wantCode(e.t, err, apierr.MergeConflict).Details.(*core.ConflictDetails).DraftID
		}, core.DraftConflicted, 2},
		{"open after write", func(e *env, a core.Caller, idem *core.Idempotency) string {
			crash := crashAt(e, commitPointWritten)
			r, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "a", Idem: idem, Changes: []core.Change{put("/kb/a.md", "a\n")}})
			if !errors.Is(err, crash) {
				e.t.Fatalf("first: %v", err)
			}
			return r.DraftID
		}, core.DraftAbandoned, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			a := e.agent("/kb/")
			idem := commitIdem(e, "reused")
			first := tc.first(e, a, idem)
			if first == "" || head(e) != tc.head {
				t.Fatalf("first draft %q, head %d", first, head(e))
			}
			if st, scope, rq := draftCols(e, first); st != core.DraftOpen && (scope != nil || rq != nil) {
				t.Fatalf("first draft out of the commit (state %d) keeps scope %x request %x", st, scope, rq)
			}

			idem = reuseIdem(e, idem)
			r, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "b", Idem: idem, Changes: []core.Change{put("/kb/b.md", "b\n")}})
			must(t, err)
			if r.DraftID == first || r.Seq != tc.head+1 || r.Unchanged {
				t.Fatalf("second %+v, first draft %s", r, first)
			}
			if got := e.read(a, "main", "/kb/b.md"); string(got.Content) != "b\n" {
				t.Fatalf("b.md %q", got.Content)
			}
			if n := e.count(`SELECT count(*) FROM changeset_files WHERE seq = $1`, r.Seq); n != 1 {
				t.Fatalf("second changeset has %d files", n)
			}
			if st, scope, rq := draftCols(e, first); st != tc.state || scope != nil || rq != nil {
				t.Fatalf("first draft state %d scope %x request %x", st, scope, rq)
			}
			if st, scope, rq := draftCols(e, r.DraftID); st != core.DraftMerged || scope != nil || rq != nil {
				t.Fatalf("second draft state %d scope %x request %x", st, scope, rq)
			}
			if st, status, _ := idemRow(e, idem); st != 2 || status != 200 {
				t.Fatalf("idempotency record %d %d", st, status)
			}
		})
	}
}

// Changing the retention: section of .hum/merge.yaml needs admin (D30):
// OP_FORBIDDEN from the merge step is final, the temporary draft is
// abandoned, and the refusal is one "commit" audit row, not two.
func TestCommitRetentionNeedsAdmin(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	cfg := "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 3\n"
	req := core.CommitRequest{Message: "cfg", Changes: []core.Change{put("/kb/.hum/merge.yaml", cfg)}, Idem: commitIdem(e, "cfg")}
	_, err := e.svc.Commit(e.ctx, a, req)
	ce := wantCode(t, err, apierr.OpForbidden)
	if ce.Details.(*core.PathForbiddenDetails).Need != core.OpAdmin {
		t.Fatalf("details %+v", ce.Details)
	}
	if n := e.count(`SELECT count(*) FROM drafts WHERE kind = 2 AND state = 6 AND commit_scope IS NULL AND commit_request IS NULL`); n != 1 {
		t.Fatalf("%d abandoned temporary drafts", n)
	}
	if n := e.count(`SELECT count(*) FROM drafts WHERE state IN (1, 4)`); n != 0 {
		t.Fatalf("%d drafts left open", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'commit'`); n != 1 {
		t.Fatalf("%d commit audit rows, want 1", n)
	}
	if st, status, _ := idemRow(e, req.Idem); st != 2 || status != 403 {
		t.Fatalf("idempotency record %d %d", st, status)
	}
	if head(e) != 0 {
		t.Fatalf("head %d", head(e))
	}
	adm, _ := e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin}})
	req.Idem = commitIdem(e, "cfg-admin")
	r, err := e.svc.Commit(e.ctx, adm, req)
	must(t, err)
	if r.Seq != 1 {
		t.Fatalf("admin commit %+v", r)
	}
}

// Core called again with a key whose result is stored (the API replays it
// instead): IDEM_IN_PROGRESS, and no temporary draft is opened.
func TestCommitCalledAgainAfterDone(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	req := core.CommitRequest{Message: "m", Changes: []core.Change{put("/kb/a.md", "a\n")}, Idem: commitIdem(e, "k1")}
	_, err := e.svc.Commit(e.ctx, a, req)
	must(t, err)
	_, err = e.svc.Commit(e.ctx, a, req)
	wantCode(t, err, apierr.IdemInProgress)
	if n := e.count(`SELECT count(*) FROM drafts`); n != 1 || head(e) != 1 {
		t.Fatalf("%d drafts, head %d", n, head(e))
	}
}

// While the commit is in flight (stopped after open, or after write) its
// temporary draft is not an active change, and its expiry sends no
// draft.state_changed. Expiry lets go of the key, so the retry opens a new
// draft and finishes. (Whether GET /drafts lists it by default is D45's.)
func TestCommitInFlightHidden(t *testing.T) {
	for _, point := range []string{commitPointOpened, commitPointWritten} {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			a := e.agent("/kb/")
			req := core.CommitRequest{Message: "w", Idem: commitIdem(e, "hidden-"+point), Changes: []core.Change{put("/kb/w.md", "w\n")}}
			crash := crashAt(e, point)
			tmp, err := e.svc.Commit(e.ctx, a, req)
			if !errors.Is(err, crash) {
				t.Fatalf("first: %v", err)
			}
			normal := e.open(a, "normal", "/kb/")
			e.write(a, normal.Draft.ID, 0, put("/kb/w.md", "n\n"))

			ac, err := e.svc.ActiveChanges(e.ctx, a, []string{"/kb/w.md", "/kb/"}, "")
			must(t, err)
			for _, x := range ac {
				if x.DraftID == tmp.DraftID {
					t.Fatalf("in-flight draft is an active change: %+v", x)
				}
			}
			if !slices.ContainsFunc(ac, func(x core.ActiveChange) bool { return x.DraftID == normal.Draft.ID }) {
				t.Fatalf("active changes %+v miss the normal draft", ac)
			}

			n, err := e.svc.ExpireDrafts(e.ctx, time.Now().Add(core.DraftTTL+24*time.Hour))
			must(t, err)
			if n != 2 {
				t.Fatalf("expired %d", n)
			}
			if got := eventsFor(e, tmp.DraftID); len(got) != 0 {
				t.Fatalf("events of the in-flight draft %v", got)
			}
			if got := eventsFor(e, normal.Draft.ID); !slices.Contains(got, string(core.EventDraftStateChanged)) {
				t.Fatalf("events of the normal draft %v", got)
			}
			if st, scope, rq := draftCols(e, tmp.DraftID); st != core.DraftExpired || scope != nil || rq != nil {
				t.Fatalf("expired draft state %d scope %x request %x", st, scope, rq)
			}
			r, err := e.svc.Commit(e.ctx, a, req)
			must(t, err)
			if r.DraftID == tmp.DraftID || r.Seq != 1 {
				t.Fatalf("retry %+v", r)
			}
		})
	}
}

// A kept conflicted temporary draft is its owner's: listed and an active
// change; resolved, it stays listed while open.
func TestCommitHandedOverListed(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a, other := e.agent("/kb/"), e.agent("/kb/")
	e.commit(other, put("/kb/s.md", "a\n"))
	e.commit(other, modify("/kb/s.md", h("a\n"), "b\n"))
	_, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Base: "main@1", Message: "c", Idem: commitIdem(e, "kept"),
		Changes: []core.Change{modify("/kb/s.md", h("a\n"), "c\n")}})
	id := wantCode(t, err, apierr.MergeConflict).Details.(*core.ConflictDetails).DraftID
	listed := func() bool {
		p, err := e.svc.ListDrafts(e.ctx, a, core.ListDraftsRequest{})
		must(t, err)
		return slices.ContainsFunc(p.Drafts, func(d core.Draft) bool { return d.ID == id })
	}
	if !listed() {
		t.Fatal("conflicted draft not listed")
	}
	ac, err := e.svc.ActiveChanges(e.ctx, other, []string{"/kb/s.md"}, "")
	must(t, err)
	if !slices.ContainsFunc(ac, func(x core.ActiveChange) bool { return x.DraftID == id }) {
		t.Fatalf("active changes %+v", ac)
	}
	d, err := e.svc.GetDraft(e.ctx, a, id)
	must(t, err)
	_, err = e.svc.Resolve(e.ctx, a, core.ResolveRequest{DraftID: id, ExpectedRev: d.Rev,
		Resolutions: []core.Resolution{{Path: "/kb/s.md", Take: core.TakeContent, Content: []byte("b\nc\n")}}})
	must(t, err)
	if d, err = e.svc.GetDraft(e.ctx, a, id); err != nil || d.State != core.DraftOpen {
		t.Fatalf("resolved draft %+v %v", d, err)
	}
	if !listed() {
		t.Fatal("resolved open draft not listed")
	}
}

// A second request with the same key (it took over the lease) runs the
// whole commit while the first is held at a point. The first then answers
// IDEM_IN_PROGRESS and leaves the draft as the second left it: merged
// once, not abandoned.
func TestCommitConcurrentSameKey(t *testing.T) {
	for _, point := range []string{commitPointOpened, commitPointWritten, commitPointMerge} {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			a := e.agent("/kb/")
			idem := commitIdem(e, "race-"+point)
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
				r, err := e.svc.Commit(e.ctx, a, req)
				done <- out{r, err}
			}()
			select {
			case <-reached:
			case <-time.After(time.Minute):
				t.Fatal("first request did not reach " + point)
			}
			second, err := e.svc.Commit(e.ctx, a, req)
			must(t, err)
			close(release)
			first := <-done
			wantCode(t, first.err, apierr.IdemInProgress)
			if first.r.DraftID != second.DraftID {
				t.Fatalf("requests used drafts %s and %s", first.r.DraftID, second.DraftID)
			}
			if st, _, _ := draftCols(e, second.DraftID); st != core.DraftMerged {
				t.Fatalf("draft state %d, want merged", st)
			}
			if head(e) != 1 || e.count(`SELECT count(*) FROM drafts`) != 1 {
				t.Fatalf("head %d, %d drafts", head(e), e.count(`SELECT count(*) FROM drafts`))
			}
			if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'commit'`); n != 1 {
				t.Fatalf("%d commit audit rows", n)
			}
			if st, status, _ := idemRow(e, idem); st != 2 || status != 200 {
				t.Fatalf("idempotency record %d %d", st, status)
			}
		})
	}
}

// Two requests with the same key both find no draft; the second inserts
// first, so the first one's insert hits drafts_commit_scope, reads the
// second one's draft and finishes the commit on it. The second, held
// after opening, then answers IDEM_IN_PROGRESS without abandoning it.
func TestCommitConcurrentOpen(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	req := core.CommitRequest{Message: "race", Idem: commitIdem(e, "race-open"), Changes: []core.Change{put("/kb/r.md", "r\n")}}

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
		case p == commitPointOpening && n == 1: // A found nothing; hold before the insert
			close(aOpening)
			<-releaseA
		case p == commitPointOpened && n == 1: // B inserted; hold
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
	wait := func(ch chan struct{}, what string) {
		select {
		case <-ch:
		case <-time.After(time.Minute):
			t.Fatal(what)
		}
	}
	go func() {
		r, err := e.svc.Commit(e.ctx, a, req)
		da <- out{r, err}
	}()
	wait(aOpening, "A did not reach opening")
	go func() {
		r, err := e.svc.Commit(e.ctx, a, req)
		db <- out{r, err}
	}()
	wait(bOpened, "B did not open its draft")
	close(releaseA)
	ra := <-da
	if ra.err != nil || ra.r.Seq != 1 {
		t.Fatalf("A: %+v %v", ra.r, ra.err)
	}
	close(releaseB)
	rb := <-db
	wantCode(t, rb.err, apierr.IdemInProgress)
	if ra.r.DraftID != rb.r.DraftID {
		t.Fatalf("A used %s, B opened %s", ra.r.DraftID, rb.r.DraftID)
	}
	if st, _, _ := draftCols(e, ra.r.DraftID); st != core.DraftMerged {
		t.Fatalf("draft state %d", st)
	}
	if head(e) != 1 || e.count(`SELECT count(*) FROM drafts`) != 1 {
		t.Fatalf("head %d, %d drafts", head(e), e.count(`SELECT count(*) FROM drafts`))
	}
}
