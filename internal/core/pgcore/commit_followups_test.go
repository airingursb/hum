package pgcore

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Follow-ups from sosonawang's review of #204.

// Two requests with the same key and different bodies at once (#204
// review): both miss in the look-up, the first opens its draft, the
// second's insert loses the race on drafts_commit_scope. The second must
// answer IDEM_IN_PROGRESS and leave the first's draft alone; abandoning it
// (its hash differs) would make the first fail too, and the two would keep
// abandoning each other's drafts.
func TestCommitConcurrentDifferentBodies(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	idem := commitIdem(e, "racing")

	var mu sync.Mutex
	arrived, opened := 0, 0
	both := make(chan struct{})
	firstOpened := make(chan struct{})
	secondDone := make(chan struct{})
	e.svc.commitHook = func(p string) error {
		switch p {
		case commitPointOpening:
			mu.Lock()
			arrived++
			n := arrived
			if n == 2 {
				close(both)
			}
			mu.Unlock()
			<-both // both have looked up and found nothing
			if n == 2 {
				<-firstOpened // insert only after the first's draft is in
			}
		case commitPointOpened:
			mu.Lock()
			opened++
			n := opened
			mu.Unlock()
			if n == 1 {
				close(firstOpened)
				<-secondDone // write and merge only once the second is done
			}
		}
		return nil
	}

	type out struct {
		body string
		r    core.CommitResult
		err  error
	}
	results := make(chan out, 2)
	for _, body := range []string{"a", "b"} {
		go func() {
			r, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: body, Idem: idem, Changes: []core.Change{put("/kb/"+body+".md", body+"\n")}})
			results <- out{body, r, err}
		}()
	}
	second := <-results // the first is held until the second is done
	close(secondDone)
	first := <-results
	wantCode(t, second.err, apierr.IdemInProgress)
	if first.err != nil {
		t.Fatalf("first (%s): %v", first.body, first.err)
	}
	if first.r.Seq != 1 || head(e) != 1 {
		t.Fatalf("first %+v head %d", first.r, head(e))
	}
	if got := string(e.read(a, "main", "/kb/"+first.body+".md").Content); got != first.body+"\n" {
		t.Fatalf("merged %q", got)
	}
	if n := e.count(`SELECT count(*) FROM drafts`); n != 1 {
		t.Fatalf("%d drafts", n)
	}
	if n := e.count(`SELECT count(*) FROM drafts WHERE state = 6`); n != 0 {
		t.Fatalf("%d abandoned drafts", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'draft.abandon'`); n != 0 {
		t.Fatalf("%d draft.abandon rows", n)
	}
}

// Without an idempotency record (core called directly; the API always has
// one) nobody can resume the commit by key, so its temporary draft is never
// in flight: a commit that stops half-way leaves a draft its owner can write
// and abandon, not one frozen until it expires.
func TestCommitWithoutKeyNotInFlight(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	crash := crashAt(e, commitPointWritten)
	first, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "m", Changes: []core.Change{put("/kb/a.md", "a\n")}})
	if !errors.Is(err, crash) || first.DraftID == "" {
		t.Fatalf("first: %+v %v", first, err)
	}
	id := first.DraftID
	if st, scope, rq := draftCols(e, id); st != core.DraftOpen || scope != nil || rq != nil {
		t.Fatalf("draft state %d scope %x request %x", st, scope, rq)
	}
	w := e.write(a, id, 1, modify("/kb/a.md", h("a\n"), "b\n"))
	if w.Rev != 2 {
		t.Fatalf("write %+v", w)
	}
	d, err := e.svc.Abandon(e.ctx, a, id, nil)
	must(t, err)
	if d.State != core.DraftAbandoned || head(e) != 0 {
		t.Fatalf("draft %+v head %d", d, head(e))
	}
}

// The same key and the same body after the key's idempotency record is gone
// (older than IdempotencyTTL, or released): the earlier result is no longer
// known, so the request runs again with a new temporary draft. This pins
// what that gives once the first one merged. With base pinned to the
// version the caller read (as hum commit sends it), the same change meets
// itself in the three-way merge and comes back unchanged (7.14). With the
// default base (the head) base_blob no longer matches: BASE_MISMATCH, the
// new draft abandoned. Main moves only once either way.
func TestCommitSameBodyAfterRecordGone(t *testing.T) {
	for _, op := range []string{"add", "modify"} {
		for _, pinned := range []bool{true, false} {
			name := op + "/base head"
			if pinned {
				name = op + "/base pinned"
			}
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				e.repo("kb")
				a := e.agent("/kb/")
				ch := put("/kb/a.md", "a\n")
				if op == "modify" {
					e.commit(a, put("/kb/a.md", "a\n"))
					ch = modify("/kb/a.md", h("a\n"), "b\n")
				}
				start := head(e)
				idem := commitIdem(e, "again")
				req := core.CommitRequest{Message: "m", Idem: idem, Changes: []core.Change{ch}}
				if pinned {
					req.Base = fmt.Sprintf("main@%d", start)
				}
				first, err := e.svc.Commit(e.ctx, a, req)
				must(t, err)
				if first.Seq != start+1 || first.Unchanged {
					t.Fatalf("first %+v", first)
				}
				req.Idem = reuseIdem(e, idem)
				r, err := e.svc.Commit(e.ctx, a, req)
				if r.DraftID == "" || r.DraftID == first.DraftID {
					t.Fatalf("second draft %q, first %q", r.DraftID, first.DraftID)
				}
				if pinned {
					must(t, err)
					if !r.Unchanged || r.Seq != start+1 {
						t.Fatalf("again %+v", r)
					}
				} else {
					wantCode(t, err, apierr.BaseMismatch)
					if st, _, _ := draftCols(e, r.DraftID); st != core.DraftAbandoned {
						t.Fatalf("second draft state %d", st)
					}
				}
				if head(e) != start+1 {
					t.Fatalf("head %d, want %d", head(e), start+1)
				}
			})
		}
	}
}

// The changeset carries the request's ticket when the key has none, and
// the key's ticket when it has one (openapi POST /commit), in the stored
// row and in what the changeset hash covers.
func TestCommitTicketOnChangeset(t *testing.T) {
	for _, tc := range []struct{ name, key, req, want string }{
		{"key without ticket", "", "HUM-12", "HUM-12"},
		{"key with ticket", "HUM-9", "HUM-12", "HUM-9"},
		{"neither", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			a := e.agent("/kb/")
			a.Ticket = tc.key
			r, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "kb: register", Ticket: tc.req, Idem: commitIdem(e, "k1"),
				Changes: []core.Change{put("/kb/a.md", "a\n")}})
			must(t, err)
			cs, err := e.svc.Changeset(e.ctx, a, "main", r.Seq)
			must(t, err)
			if cs.By.Ticket != tc.want {
				t.Fatalf("changeset ticket %q, want %q", cs.By.Ticket, tc.want)
			}
			if got := changesetHash(cs.ParentHash, cs); got != cs.Hash || got != r.ChangesetHash {
				t.Fatalf("changeset hash %x does not cover the stored row (%x)", cs.Hash, got)
			}
		})
	}
}
