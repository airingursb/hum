package pgcore

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// mergeLimitEnv is newEnv with MergeMaxTextBytes set.
func mergeLimitEnv(t *testing.T, limit int64) *env {
	e := newEnv(t)
	svc, err := New(Config{Pool: e.pool, Objects: e.obj, Merger: &testMerger{}, Notifier: e.note, MergeMaxTextBytes: limit})
	must(t, err)
	e.svc = svc
	return e
}

// race writes base, merges a's change to it, and returns the error of
// merging b's change made on the same base.
func (e *env) race(path, base, a, b string) error {
	e.t.Helper()
	ca, cb := e.agent("/kb/"), e.agent("/kb/")
	e.commit(ca, put(path, base))
	da, db := e.open(ca, "A"), e.open(cb, "B")
	wa := e.write(ca, da.Draft.ID, 0, modify(path, h(base), a))
	wb := e.write(cb, db.Draft.ID, 0, modify(path, h(base), b))
	if _, err := e.svc.Merge(e.ctx, ca, core.MergeRequest{DraftID: da.Draft.ID, Rev: wa.Rev}); err != nil {
		e.t.Fatal(err)
	}
	// Merging b must decide from the blobs rows alone: drop the content of
	// all three so that reading any of them fails the merge.
	for _, s := range []string{base, a, b} {
		must(e.t, e.obj.Delete(e.ctx, blobKey(h(s), blobLevel, 0)))
	}
	_, err := e.svc.Merge(e.ctx, cb, core.MergeRequest{DraftID: db.Draft.ID, Rev: wb.Rev})
	return err
}

// #85: a text file over MergeMaxTextBytes is not read for a three-way
// merge; both sides changing it is a conflict, reported as strategy none.
func TestMergeTextOverLimit(t *testing.T) {
	e := mergeLimitEnv(t, 16)
	e.repo("kb")
	// both only appended: testMerger would merge these if it saw them
	err := e.race("/kb/log.md", "base line\n", "base line\nfrom a\n", "base line\nfrom b\n")
	c := wantCode(t, err, apierr.MergeConflict).Details.(*core.ConflictDetails).Conflicts[0]
	if c.Kind != core.ConflictBothModified || c.Strategy != core.StrategyNone || len(c.Hunks) != 0 ||
		*c.Base != h("base line\n") || *c.Target != h("base line\nfrom a\n") || *c.Draft != h("base line\nfrom b\n") {
		t.Fatalf("conflict %+v", c)
	}
}

// The limit holds under an append rule too (07 7.5: "same limit as text"):
// two appends to a file over it are a conflict, not read.
func TestMergeAppendOverLimit(t *testing.T) {
	e := mergeLimitEnv(t, 16)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/.hum/merge.yaml", "rules:\n  - paths: [\"**/*.log\"]\n    strategy: append\n"))
	err := e.race("/kb/run.log", "base line\n", "base line\nfrom a\n", "base line\nfrom b\n")
	c := wantCode(t, err, apierr.MergeConflict).Details.(*core.ConflictDetails).Conflicts[0]
	if c.Kind != core.ConflictBothModified || c.Strategy != core.StrategyNone || len(c.Hunks) != 0 {
		t.Fatalf("conflict %+v", c)
	}
}

// Binary content is a conflict without reading it, whatever its size.
func TestMergeBinaryUnread(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	err := e.race("/kb/a.bin", "bin\x00base", "bin\x00a", "bin\x00b")
	c := wantCode(t, err, apierr.MergeConflict).Details.(*core.ConflictDetails).Conflicts[0]
	if c.Kind != core.ConflictBinary {
		t.Fatalf("conflict %+v", c)
	}
}

// At or under the limit, text still merges three-way.
func TestMergeTextAtLimit(t *testing.T) {
	e := mergeLimitEnv(t, int64(len("base line\nfrom b\n")))
	e.repo("kb")
	a, b := e.agent("/kb/"), e.agent("/kb/")
	e.commit(a, put("/kb/log.md", "base line\n"))
	da, db := e.open(a, "A"), e.open(b, "B")
	wa := e.write(a, da.Draft.ID, 0, modify("/kb/log.md", h("base line\n"), "base line\nfrom a\n"))
	wb := e.write(b, db.Draft.ID, 0, modify("/kb/log.md", h("base line\n"), "base line\nfrom b\n"))
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: da.Draft.ID, Rev: wa.Rev})
	must(t, err)
	_, err = e.svc.Merge(e.ctx, b, core.MergeRequest{DraftID: db.Draft.ID, Rev: wb.Rev})
	must(t, err)
	if got := e.content(a, "main", "/kb/log.md"); got != "base line\nfrom a\nfrom b\n" {
		t.Fatalf("merged %q", got)
	}
}

func TestMergeMaxTextDefault(t *testing.T) {
	if s := (&Service{}); s.mergeMaxText() != 16<<20 {
		t.Fatalf("default %d", s.mergeMaxText())
	}
}
