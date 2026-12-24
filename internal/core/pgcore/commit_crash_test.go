package pgcore

import (
	"errors"
	"slices"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Crash and retry tests of POST /commit, ported from #210 (sosonawang)
// and adapted to D45. commitHook stops a commit at a crash point as if
// humd had exited there.

// crashAt arms commitHook to fail once at point and returns the error.
func crashAt(e *env, point string) error {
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

// A crash after each step: the retry with the same key finds the same
// temporary draft, main moves once and the result is what a run without
// the crash returns. Core called once more with the finished key opens
// nothing.
func TestCommitRetryAfterCrash(t *testing.T) {
	for _, point := range []string{commitPointOpened, commitPointWritten, commitPointMerge} {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			a := e.agent("/kb/")
			crash := crashAt(e, point)
			idem := commitIdem(e, "wq-"+point)
			req := core.CommitRequest{Message: "kb: timeline", Idem: idem, Changes: []core.Change{put("/kb/t.md", "a\n"), put("/kb/u.md", "b\n")}}
			first, err := e.svc.Commit(e.ctx, a, req)
			if !errors.Is(err, crash) || first.DraftID == "" {
				t.Fatalf("first call: %+v %v", first, err)
			}
			if head(e) != 0 {
				t.Fatalf("head after crash %d", head(e))
			}
			if st, _, _ := idemRow(e, idem); st != 1 {
				t.Fatalf("idempotency record finished after a crash: %d", st)
			}
			r, err := e.svc.Commit(e.ctx, a, req)
			must(t, err)
			if r.DraftID != first.DraftID || r.Seq != 1 || r.Unchanged {
				t.Fatalf("retry %+v, first draft %s", r, first.DraftID)
			}
			if n := e.count(`SELECT count(*) FROM drafts`); n != 1 {
				t.Fatalf("%d drafts", n)
			}
			if n := e.count(`SELECT count(*) FROM draft_revisions WHERE draft_id = $1`, r.DraftID); n != 1 {
				t.Fatalf("%d revisions", n)
			}
			if st, status, _ := idemRow(e, idem); st != 2 || status != 200 {
				t.Fatalf("idempotency record %d %d", st, status)
			}
			if got := eventsFor(e, r.DraftID); !slices.Equal(got, []string{string(core.EventChangesetMerged)}) {
				t.Fatalf("events %v", got)
			}
			if got := auditFor_(e, r.DraftID); !slices.Equal(got, []string{"commit"}) {
				t.Fatalf("audit %v", got)
			}
			if st, scope, rq := draftCols(e, r.DraftID); st != core.DraftMerged || scope != nil || rq != nil {
				t.Fatalf("merged draft state %d scope %x request %x", st, scope, rq)
			}
			// The API replays the stored result; core reached again answers
			// IDEM_IN_PROGRESS and adds nothing.
			_, err = e.svc.Commit(e.ctx, a, req)
			wantCode(t, err, apierr.IdemInProgress)
			if head(e) != 1 || e.count(`SELECT count(*) FROM drafts`) != 1 || e.count(`SELECT count(*) FROM changesets`) != 1 {
				t.Fatalf("after the extra call: head %d", head(e))
			}
		})
	}
}
