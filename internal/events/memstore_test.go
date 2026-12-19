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
