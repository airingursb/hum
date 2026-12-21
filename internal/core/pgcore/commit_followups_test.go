package pgcore

import (
	"errors"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// Follow-ups from sosonawang's review of #204.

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
