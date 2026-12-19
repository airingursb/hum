package events

import (
	"context"
	"testing"
)

// TestMemStoreHoldsBackOpenIDs checks the OutboxAfter ordering contract: an
// id taken but not committed hides every id above it until it commits or
// rolls back.
func TestMemStoreHoldsBackOpenIDs(t *testing.T) {
	ctx := context.Background()
	m := NewMemStore(nil)
	m.Append(OutboxEvent{Type: "changeset.merged"}) // 1
	a := m.Begin()                                  // 2, open
	m.Append(OutboxEvent{Type: "changeset.merged"}) // 3, committed after 2 was taken
	b := m.Begin()                                  // 4, open

	got := func() []int64 {
		t.Helper()
		evs, err := m.OutboxAfter(ctx, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		out := []int64{}
		for _, ev := range evs {
			out = append(out, ev.EventID)
		}
		return out
	}
	if g := got(); !equalIDs(g, []int64{1}) {
		t.Fatalf("with 2 open: %v, want [1]", g)
	}
	if n := m.MaxEventID(); n != 1 {
		t.Fatalf("MaxEventID with 2 open = %d, want 1", n)
	}
	a.Commit(OutboxEvent{Type: "draft.conflict"})
	if g := got(); !equalIDs(g, []int64{1, 2, 3}) {
		t.Fatalf("with 4 open: %v, want [1 2 3]", g)
	}
	b.Rollback()
	m.Append(OutboxEvent{Type: "changeset.merged"}) // 5
	if g := got(); !equalIDs(g, []int64{1, 2, 3, 5}) {
		t.Fatalf("after rollback: %v, want [1 2 3 5] (4 is a gap)", g)
	}
	if n := m.MaxEventID(); n != 5 {
		t.Fatalf("MaxEventID = %d, want 5", n)
	}
}
