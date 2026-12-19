package pgcore

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// Lock order (7.6): a transaction that locks more than one draft row locks
// the draft below before the drafts stacked on it, and every transaction
// takes its draft row locks before audit_chain_head and the outbox. These
// tests run the pairs that touch both a draft below and a stacked draft at
// the same time; a wrong order shows up as a deadlock (40P01), which the
// core reports as INTERNAL.

// writeLoop writes n new files to draft id one after another and returns
// the first error.
func writeLoop(e *env, c core.Caller, id string, rev, n int, start <-chan struct{}) error {
	<-start
	for i := 0; i < n; i++ {
		w, err := e.svc.WriteChanges(e.ctx, c, core.WriteChangesRequest{DraftID: id, ExpectedRev: rev,
			Changes: []core.Change{put(fmt.Sprintf("/kb/%s-%d.md", id, i), "x\n")}})
		if err != nil {
			return fmt.Errorf("write %s #%d: %w", id, i, err)
		}
		rev = w.Rev
	}
	return nil
}

// Expiring drafts below while the drafts stacked on them are written: the
// expiry locks the stacked drafts before it touches the audit chain.
func TestStackLockOrderExpire(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	ag := e.agent("/kb/")
	e.commit(ag, put("/kb/base.md", "base\n"))
	const k = 8
	var below, above []string
	revs := map[string]int{}
	for i := 0; i < k; i++ {
		a := e.open(ag, fmt.Sprintf("below %d", i))
		e.write(ag, a.Draft.ID, 0, put(fmt.Sprintf("/kb/below-%d.md", i), "a\n"))
		b := e.stack(ag, a.Draft.ID)
		w := e.write(ag, b.Draft.ID, 0, put(fmt.Sprintf("/kb/above-%d.md", i), "b\n"))
		below, above = append(below, a.Draft.ID), append(above, b.Draft.ID)
		revs[b.Draft.ID] = w.Rev
	}
	_, err := e.pool.Exec(e.ctx, `UPDATE drafts SET expires_at = now() - interval '1 hour' WHERE draft_id = ANY($1)`, below)
	must(t, err)

	start := make(chan struct{})
	errs := make(chan error, k+1)
	var wg sync.WaitGroup
	for _, id := range above {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			errs <- writeLoop(e, ag, id, revs[id], 6, start)
		}(id)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		n, err := e.svc.ExpireDrafts(e.ctx, time.Now())
		if err == nil && n != k {
			err = fmt.Errorf("expired %d drafts, want %d", n, k)
		}
		errs <- err
	}()
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range above {
		if d := e.draft(ag, id); d.StackedOn != "" || d.State != core.DraftOpen {
			t.Fatalf("draft %s after its draft below expired: %+v", id, d)
		}
	}
}

// Merging a draft below while the draft stacked on it is written and
// followed (Airing's review of #38: A merge vs B write).
func TestStackLockOrderMerge(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	ag := e.agent("/kb/")
	e.commit(ag, put("/kb/base.md", "base\n"))
	for round := 0; round < 10; round++ {
		a := e.open(ag, fmt.Sprintf("below %d", round))
		wa := e.write(ag, a.Draft.ID, 0, put(fmt.Sprintf("/kb/below-%d.md", round), "a\n"))
		b := e.stack(ag, a.Draft.ID)
		wb := e.write(ag, b.Draft.ID, 0, put(fmt.Sprintf("/kb/above-%d.md", round), "b\n"))
		// a second write on A, so B's next write has to follow it first
		wa = e.write(ag, a.Draft.ID, wa.Rev, put(fmt.Sprintf("/kb/below-%d-2.md", round), "a\n"))

		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			errs <- writeLoop(e, ag, b.Draft.ID, wb.Rev, 4, start)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, err := e.svc.Merge(e.ctx, ag, core.MergeRequest{DraftID: a.Draft.ID, Rev: wa.Rev})
			errs <- err
		}()
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if d := e.draft(ag, b.Draft.ID); d.StackedOn != "" {
			t.Fatalf("round %d: draft %s still stacked after the merge below: %+v", round, b.Draft.ID, d)
		}
	}
}

// Abandoning drafts below while the drafts stacked on them are written:
// the abandon writes its state event before it locks the stacked drafts, so
// the outbox lock must not be taken until the end of the transaction.
func TestStackLockOrderAbandon(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	ag := e.agent("/kb/")
	e.commit(ag, put("/kb/base.md", "base\n"))
	const k = 8
	var below, above []string
	revs := map[string]int{}
	for i := 0; i < k; i++ {
		a := e.open(ag, fmt.Sprintf("below %d", i))
		e.write(ag, a.Draft.ID, 0, put(fmt.Sprintf("/kb/below-%d.md", i), "a\n"))
		b := e.stack(ag, a.Draft.ID)
		w := e.write(ag, b.Draft.ID, 0, put(fmt.Sprintf("/kb/above-%d.md", i), "b\n"))
		below, above = append(below, a.Draft.ID), append(above, b.Draft.ID)
		revs[b.Draft.ID] = w.Rev
	}
	start := make(chan struct{})
	errs := make(chan error, 2*k)
	var wg sync.WaitGroup
	for i := range above {
		wg.Add(2)
		go func(id string) {
			defer wg.Done()
			errs <- writeLoop(e, ag, id, revs[id], 6, start)
		}(above[i])
		go func(id string) {
			defer wg.Done()
			<-start
			_, err := e.svc.Abandon(e.ctx, ag, id, nil)
			errs <- err
		}(below[i])
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}
