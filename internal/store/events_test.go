package store_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/events/eventstest"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

type pgEvents struct{ *store.EventStore }

func (p pgEvents) Append(t testing.TB, ev events.OutboxEvent) events.OutboxEvent {
	t.Helper()
	out, err := p.EventStore.Append(context.Background(), ev)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (p pgEvents) PutWebhook(t testing.TB, h events.Webhook) {
	t.Helper()
	if err := p.EventStore.PutWebhook(context.Background(), h); err != nil {
		t.Fatal(err)
	}
}

func (p pgEvents) DeleteWebhook(t testing.TB, id string) {
	t.Helper()
	if err := p.EventStore.DeleteWebhook(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

func (p pgEvents) Webhook(t testing.TB, id string) (events.Webhook, bool) {
	t.Helper()
	h, ok, err := p.EventStore.Webhook(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return h, ok
}

func (p pgEvents) MaxEventID(t testing.TB) int64 {
	t.Helper()
	id, err := p.EventStore.MaxEventID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPGEventStoreContract(t *testing.T) {
	eventstest.Run(t, func(t *testing.T, now func() time.Time) eventstest.Fixture {
		return pgEvents{store.NewEventStore(pgtest.New(t).Pool, store.WithClock(now))}
	})
}

// TestOutboxCommitOrder checks that event ids become visible in order even
// when the transaction that took the lower id commits last: the second
// writer waits on the first, so a reader never sees a gap that fills later.
func TestOutboxCommitOrder(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	s := store.NewEventStore(db.Pool)

	tx1, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ev1, err := store.AppendOutbox(ctx, tx1, events.OutboxEvent{Type: "draft.created", Payload: json.RawMessage(`{"n":1}`)})
	if err != nil {
		t.Fatal(err)
	}

	second := make(chan int64, 1)
	go func() {
		ev, err := s.Append(ctx, events.OutboxEvent{Type: "draft.created", Payload: json.RawMessage(`{"n":2}`)})
		if err != nil {
			t.Error(err)
		}
		second <- ev.EventID
	}()
	select {
	case id := <-second:
		t.Fatalf("second writer committed id %d while the first was open", id)
	case <-time.After(200 * time.Millisecond):
	}
	if evs, _ := s.OutboxAfter(ctx, 0, 10); len(evs) != 0 {
		t.Fatalf("reader sees %d events before any commit", len(evs))
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	id2 := <-second
	if id2 <= ev1.EventID {
		t.Fatalf("ids out of order: %d then %d", ev1.EventID, id2)
	}
	if evs, _ := s.OutboxAfter(ctx, 0, 10); len(evs) != 2 {
		t.Fatalf("after commits: %d events", len(evs))
	}
}

// TestDispatcherOnPG runs the real dispatcher against the PostgreSQL store:
// the receiver is down for the first attempts, the event is delivered once
// it recovers (acceptance 16).
func TestDispatcherOnPG(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	s := store.NewEventStore(db.Pool)

	var mu sync.Mutex
	var got []string
	down := true
	srv := newHookReceiver(t, func(body []byte) int {
		mu.Lock()
		defer mu.Unlock()
		if down {
			return 503
		}
		got = append(got, string(body))
		return 200
	})

	max, _ := s.MaxEventID(ctx)
	if err := s.PutWebhook(ctx, events.Webhook{HookID: "wh_1", KeyID: "k_1", URL: srv.URL, SecretEnc: []byte("secret"), Owner: "user:ann", Cursor: max}); err != nil {
		t.Fatal(err)
	}
	seq := int64(1)
	if _, err := s.Append(ctx, events.OutboxEvent{Type: core.EventType("changeset.merged"), Seq: &seq,
		Actor: json.RawMessage(`{"principal":"user:ann"}`), Payload: json.RawMessage(`{"seq":1}`)}); err != nil {
		t.Fatal(err)
	}
	d, err := events.New(events.Config{
		Store:      s,
		OpenSecret: func(b []byte) ([]byte, error) { return b, nil },
		Access:     allowAllAccess{}, AllowHTTP: true, AllowInternal: true,
		BackoffBase: time.Millisecond,
		BackoffMax:  5 * time.Millisecond,
		Timeout:     2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	h, _, _ := s.Webhook(ctx, "wh_1")
	if h.State != events.HookRetrying || h.Cursor != max || h.LastStatus != 503 {
		t.Fatalf("after failed attempt: %+v", h)
	}

	mu.Lock()
	down = false
	mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		time.Sleep(10 * time.Millisecond)
		if err := d.DeliverOnce(ctx); err != nil {
			t.Fatal(err)
		}
		h, _, _ = s.Webhook(ctx, "wh_1")
		if h.Cursor == max+1 || time.Now().After(deadline) {
			break
		}
	}
	if h.State != events.HookActive || h.Cursor != max+1 || h.Attempts != 0 {
		t.Fatalf("after recovery: %+v", h)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("receiver got %d deliveries", len(got))
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(got[0]), &body); err != nil {
		t.Fatalf("delivery body %s: %v", got[0], err)
	}
}

func TestLeasesHelper(t *testing.T) {
	ctx := context.Background()
	l := store.NewLeases(pgtest.New(t).Pool)
	if ok, err := l.Acquire(ctx, "gc:idempotency", "humd-1", time.Minute); !ok || err != nil {
		t.Fatalf("Acquire = %v, %v", ok, err)
	}
	if ok, _ := l.Acquire(ctx, "gc:idempotency", "humd-2", time.Minute); ok {
		t.Fatal("second instance got the lease")
	}
	if err := l.Release(ctx, "gc:idempotency", "humd-1"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := l.Acquire(ctx, "gc:idempotency", "humd-2", time.Minute); !ok {
		t.Fatal("released lease not free")
	}
}

// allowAllAccess sends every event unchanged; these tests check delivery,
// not path filtering (that is store.NewKeyAccess, tested on its own).
type allowAllAccess struct{}

func (allowAllAccess) Visible(_ context.Context, _ events.Webhook, ev events.OutboxEvent) (events.OutboxEvent, bool, error) {
	return ev, true, nil
}
