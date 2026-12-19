package events

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestMemStore(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	m := NewMemStore(func() time.Time { return now })

	for i := 0; i < 5; i++ {
		m.Append(OutboxEvent{Type: "changeset.merged"})
	}
	evs, err := m.OutboxAfter(ctx, 2, 2)
	if err != nil || len(evs) != 2 || evs[0].EventID != 3 || evs[1].EventID != 4 {
		t.Fatalf("OutboxAfter(2, 2) = %+v, %v", evs, err)
	}
	if evs, _ := m.OutboxAfter(ctx, 5, 10); len(evs) != 0 {
		t.Fatalf("after newest: %+v", evs)
	}

	m.PutWebhook(Webhook{HookID: "wh_1", Cursor: m.MaxEventID()})
	err = m.SaveDelivery(ctx, "wh_1", 4, Delivery{State: HookActive, Cursor: 6})
	if !errors.Is(err, ErrCursorMoved) {
		t.Fatalf("stale cursor: %v", err)
	}
	if err := m.SaveDelivery(ctx, "wh_1", 5, Delivery{State: HookRetrying, Cursor: 5, Attempts: 1, LastStatus: 500}); err != nil {
		t.Fatal(err)
	}
	if h, _ := m.Webhook("wh_1"); h.State != HookRetrying || h.Attempts != 1 || h.LastStatus != 500 {
		t.Fatalf("row = %+v", h)
	}
	if err := m.SaveDelivery(ctx, "wh_x", 0, Delivery{}); !errors.Is(err, ErrHookNotFound) {
		t.Fatalf("missing hook: %v", err)
	}

	if ok, _ := m.AcquireLease(ctx, "webhook:wh_1", "a", time.Minute); !ok {
		t.Fatal("first acquire failed")
	}
	if ok, _ := m.AcquireLease(ctx, "webhook:wh_1", "b", time.Minute); ok {
		t.Fatal("second holder got a live lease")
	}
	if ok, _ := m.AcquireLease(ctx, "webhook:wh_1", "a", time.Minute); !ok {
		t.Fatal("holder could not renew")
	}
	now = now.Add(2 * time.Minute)
	if ok, _ := m.AcquireLease(ctx, "webhook:wh_1", "b", time.Minute); !ok {
		t.Fatal("expired lease not taken over")
	}
	_ = m.ReleaseLease(ctx, "webhook:wh_1", "a") // not the holder: no-op
	if ok, _ := m.AcquireLease(ctx, "webhook:wh_1", "a", time.Minute); ok {
		t.Fatal("release by non-holder dropped the lease")
	}
	_ = m.ReleaseLease(ctx, "webhook:wh_1", "b")
	if ok, _ := m.AcquireLease(ctx, "webhook:wh_1", "a", time.Minute); !ok {
		t.Fatal("released lease not free")
	}
}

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
