// Package eventstest is the contract every events.Store must pass: the
// in-memory store in internal/events and the PostgreSQL store in
// internal/store run the same cases.
package eventstest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
)

// Fixture is a Store plus the writes core and the webhook API make, which
// the contract needs to set up rows.
type Fixture interface {
	events.Store
	// Append adds an outbox row as core would and returns it with its
	// event_id.
	Append(t testing.TB, ev events.OutboxEvent) events.OutboxEvent
	// PutWebhook inserts or replaces a webhook row (State 0 = active).
	PutWebhook(t testing.TB, h events.Webhook)
	DeleteWebhook(t testing.TB, hookID string)
	Webhook(t testing.TB, hookID string) (events.Webhook, bool)
	// MaxEventID is the newest event_id (0 when empty).
	MaxEventID(t testing.TB) int64
}

// OpenWriter is a Fixture that can hold an outbox write open: Begin takes
// the write's event_id (inserts the row in a transaction it does not commit
// yet) and returns it with a function that commits it. Fixtures that
// implement it run the OutboxOrder case; the others skip it.
type OpenWriter interface {
	Begin(t testing.TB, ev events.OutboxEvent) (id int64, commit func())
}

// NewFixture returns an empty fixture whose leases use now.
type NewFixture func(t *testing.T, now func() time.Time) Fixture

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// Run runs every case, each on a fresh fixture.
func Run(t *testing.T, newFixture NewFixture) {
	cases := []struct {
		name string
		fn   func(*testing.T, Fixture, *clock)
	}{
		{"OutboxAfter", outboxAfter},
		{"OutboxFields", outboxFields},
		{"OutboxOrder", outboxOrder},
		{"Webhooks", webhooks},
		{"SaveDelivery", saveDelivery},
		{"Leases", leases},
		{"ConcurrentLease", concurrentLease},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clk := &clock{t: time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)}
			c.fn(t, newFixture(t, clk.Now), clk)
		})
	}
}

func outboxAfter(t *testing.T, f Fixture, _ *clock) {
	ctx := context.Background()
	if f.MaxEventID(t) != 0 {
		t.Fatal("new store has events")
	}
	var ids []int64
	for i := 0; i < 5; i++ {
		ids = append(ids, f.Append(t, events.OutboxEvent{Type: core.EventType("changeset.merged"), Actor: json.RawMessage(`{}`), Payload: json.RawMessage(`{}`)}).EventID)
	}
	if !slices.IsSorted(ids) || ids[0] >= ids[4] {
		t.Fatalf("event ids not increasing: %v", ids)
	}
	if f.MaxEventID(t) != ids[4] {
		t.Fatalf("MaxEventID = %d, want %d", f.MaxEventID(t), ids[4])
	}
	evs, err := f.OutboxAfter(ctx, ids[1], 2)
	if err != nil || len(evs) != 2 || evs[0].EventID != ids[2] || evs[1].EventID != ids[3] {
		t.Fatalf("OutboxAfter(ids[1], 2) = %+v, %v", evs, err)
	}
	if evs, _ := f.OutboxAfter(ctx, ids[4], 10); len(evs) != 0 {
		t.Fatalf("after newest: %+v", evs)
	}
	if evs, _ := f.OutboxAfter(ctx, 0, 100); len(evs) != 5 {
		t.Fatalf("from start: %d events", len(evs))
	}
}

// outboxOrder checks the OutboxAfter ordering contract: while a write that
// took a lower id is open, a write that starts after it is not returned,
// whether the store makes the second writer wait (PG, the outbox lock) or
// holds its row back (MemStore). Once the first commits, both are returned
// in id order.
func outboxOrder(t *testing.T, f Fixture, _ *clock) {
	ow, ok := f.(OpenWriter)
	if !ok {
		t.Skip("fixture cannot hold an outbox write open")
	}
	ctx := context.Background()
	ev := events.OutboxEvent{Type: core.EventType("changeset.merged"), Actor: json.RawMessage(`{}`), Payload: json.RawMessage(`{}`)}
	before := f.Append(t, ev).EventID
	first, commit := ow.Begin(t, ev)

	second := make(chan int64, 1)
	go func() { second <- f.Append(t, ev).EventID }()
	time.Sleep(100 * time.Millisecond) // let the second write commit or block
	evs, err := f.OutboxAfter(ctx, before, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("with id %d open, OutboxAfter(%d) returned id %d", first, before, evs[0].EventID)
	}

	commit()
	id2 := <-second
	if id2 <= first {
		t.Fatalf("second write got id %d, not after %d", id2, first)
	}
	evs, err = f.OutboxAfter(ctx, before, 10)
	if err != nil || len(evs) != 2 || evs[0].EventID != first || evs[1].EventID != id2 {
		t.Fatalf("after commit: %+v, %v; want ids %d, %d", evs, err, first, id2)
	}
}

func outboxFields(t *testing.T, f Fixture, _ *clock) {
	ctx := context.Background()
	ref, seq := int16(1), int64(1043)
	at := time.Date(2026, 12, 20, 7, 31, 2, 114000000, time.UTC)
	in := events.OutboxEvent{
		Type:      core.EventType("changeset.merged"),
		Schema:    1,
		RefID:     &ref,
		Seq:       &seq,
		DraftID:   "d_01JFR3ZB8W1V2Q6X7Y8Z9A0B9Z",
		Prefixes:  []string{"/hum/", "/hum/docs/"},
		Paths:     []string{"/hum/docs/a.md", "/hum/docs/b.md"},
		Actor:     json.RawMessage(`{"principal":"user:ann","key_id":"k_1"}`),
		Payload:   json.RawMessage(`{"seq":1043,"files":[{"path":"/hum/docs/a.md","op":"modify"}]}`),
		CreatedAt: at,
	}
	f.Append(t, in)
	bare := f.Append(t, events.OutboxEvent{Type: core.EventType("draft.created"), Actor: json.RawMessage(`{}`), Payload: json.RawMessage(`{"draft_id":"d_2"}`), CreatedAt: at})

	evs, err := f.OutboxAfter(ctx, 0, 10)
	if err != nil || len(evs) != 2 {
		t.Fatalf("OutboxAfter = %d, %v", len(evs), err)
	}
	got := evs[0]
	if got.Type != in.Type || got.Schema != 1 || got.RefID == nil || *got.RefID != ref || got.Seq == nil || *got.Seq != seq ||
		got.DraftID != in.DraftID || !slices.Equal(got.Prefixes, in.Prefixes) || !slices.Equal(got.Paths, in.Paths) ||
		!got.CreatedAt.Equal(at) {
		t.Fatalf("event = %+v", got)
	}
	jsonEqual(t, "actor", got.Actor, in.Actor)
	jsonEqual(t, "payload", got.Payload, in.Payload)

	b := evs[1]
	if b.EventID != bare.EventID || b.RefID != nil || b.Seq != nil || b.DraftID != "" || b.Paths != nil || len(b.Prefixes) != 0 || b.Schema != 1 {
		t.Fatalf("bare event = %+v", b)
	}
}

func webhooks(t *testing.T, f Fixture, _ *clock) {
	ctx := context.Background()
	created := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	next := time.Date(2026, 12, 20, 7, 5, 0, 0, time.UTC)
	full := events.Webhook{
		HookID:        "wh_2",
		KeyID:         "k_1",
		URL:           "https://ci.example.test/hum",
		Types:         []core.EventType{"changeset.merged", "draft.conflict"},
		Prefixes:      []string{"/hum/src/"},
		SecretEnc:     []byte{0, 1, 2, 250},
		Owner:         "user:ann",
		State:         events.HookRetrying,
		Cursor:        7,
		Attempts:      3,
		NextAttemptAt: next,
		LastStatus:    503,
		LastError:     "HTTP 503",
		CreatedAt:     created,
	}
	f.PutWebhook(t, full)
	f.PutWebhook(t, events.Webhook{HookID: "wh_1", KeyID: "k_2", URL: "https://b.example.test", SecretEnc: []byte("s"), Owner: "app:b", CreatedAt: created})
	f.PutWebhook(t, events.Webhook{HookID: "wh_3", KeyID: "k_3", URL: "https://c.example.test", SecretEnc: []byte("s"), Owner: "app:c", State: events.HookPaused, CreatedAt: created})

	hs, err := f.Webhooks(ctx)
	if err != nil || len(hs) != 3 {
		t.Fatalf("Webhooks = %d, %v", len(hs), err)
	}
	if hs[0].HookID != "wh_1" || hs[1].HookID != "wh_2" || hs[2].HookID != "wh_3" {
		t.Fatalf("not sorted by hook_id: %s %s %s", hs[0].HookID, hs[1].HookID, hs[2].HookID)
	}
	if hs[0].State != events.HookActive || len(hs[0].Types) != 0 || len(hs[0].Prefixes) != 0 || !hs[0].NextAttemptAt.IsZero() ||
		hs[0].LastStatus != 0 || hs[0].LastError != "" || hs[0].Attempts != 0 {
		t.Fatalf("defaults = %+v", hs[0])
	}
	if hs[2].State != events.HookPaused {
		t.Fatalf("paused hook = %+v", hs[2])
	}
	g := hs[1]
	if g.KeyID != full.KeyID || g.URL != full.URL || !slices.Equal(g.Types, full.Types) || !slices.Equal(g.Prefixes, full.Prefixes) ||
		!bytes.Equal(g.SecretEnc, full.SecretEnc) || g.Owner != full.Owner || g.State != full.State || g.Cursor != 7 ||
		g.Attempts != 3 || !g.NextAttemptAt.Equal(next) || g.LastStatus != 503 || g.LastError != "HTTP 503" || !g.CreatedAt.Equal(created) {
		t.Fatalf("webhook = %+v", g)
	}

	f.DeleteWebhook(t, "wh_2")
	if _, ok := f.Webhook(t, "wh_2"); ok {
		t.Fatal("deleted hook still there")
	}
	if hs, _ := f.Webhooks(ctx); len(hs) != 2 {
		t.Fatalf("after delete: %d hooks", len(hs))
	}
}

func saveDelivery(t *testing.T, f Fixture, _ *clock) {
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		f.Append(t, events.OutboxEvent{Type: core.EventType("changeset.merged"), Actor: json.RawMessage(`{}`), Payload: json.RawMessage(`{}`)})
	}
	max := f.MaxEventID(t)
	f.PutWebhook(t, events.Webhook{HookID: "wh_1", KeyID: "k", URL: "https://a.example.test", SecretEnc: []byte("s"), Owner: "app:a", Cursor: max, CreatedAt: time.Now()})

	err := f.SaveDelivery(ctx, "wh_1", max-1, events.Delivery{State: events.HookActive, Cursor: max + 1})
	if !errors.Is(err, events.ErrCursorMoved) {
		t.Fatalf("stale cursor: %v", err)
	}
	next := time.Date(2026, 12, 20, 7, 1, 0, 0, time.UTC)
	if err := f.SaveDelivery(ctx, "wh_1", max, events.Delivery{State: events.HookRetrying, Cursor: max, Attempts: 1, NextAttemptAt: next, LastStatus: 500, LastError: "HTTP 500"}); err != nil {
		t.Fatal(err)
	}
	h, _ := f.Webhook(t, "wh_1")
	if h.State != events.HookRetrying || h.Cursor != max || h.Attempts != 1 || !h.NextAttemptAt.Equal(next) || h.LastStatus != 500 || h.LastError != "HTTP 500" {
		t.Fatalf("row = %+v", h)
	}
	// Success clears the retry columns (zero values = NULL).
	if err := f.SaveDelivery(ctx, "wh_1", max, events.Delivery{State: events.HookActive, Cursor: max + 1}); err != nil {
		t.Fatal(err)
	}
	h, _ = f.Webhook(t, "wh_1")
	if h.State != events.HookActive || h.Cursor != max+1 || h.Attempts != 0 || !h.NextAttemptAt.IsZero() || h.LastStatus != 0 || h.LastError != "" {
		t.Fatalf("row after success = %+v", h)
	}
	// Other fields are untouched.
	if h.URL != "https://a.example.test" || h.Owner != "app:a" || !bytes.Equal(h.SecretEnc, []byte("s")) {
		t.Fatalf("subscription changed: %+v", h)
	}
	if err := f.SaveDelivery(ctx, "wh_x", 0, events.Delivery{}); !errors.Is(err, events.ErrHookNotFound) {
		t.Fatalf("missing hook: %v", err)
	}
}

func leases(t *testing.T, f Fixture, clk *clock) {
	ctx := context.Background()
	name := events.LeaseName("wh_1")
	acquire := func(holder string) bool {
		t.Helper()
		ok, err := f.AcquireLease(ctx, name, holder, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !acquire("a") {
		t.Fatal("first acquire failed")
	}
	if acquire("b") {
		t.Fatal("second holder got a live lease")
	}
	clk.Add(30 * time.Second)
	if !acquire("a") {
		t.Fatal("holder could not renew")
	}
	clk.Add(45 * time.Second) // inside the renewed lease
	if acquire("b") {
		t.Fatal("renewal did not extend the lease")
	}
	clk.Add(time.Minute)
	if !acquire("b") {
		t.Fatal("expired lease not taken over")
	}
	if err := f.ReleaseLease(ctx, name, "a"); err != nil { // not the holder: no-op
		t.Fatal(err)
	}
	if acquire("a") {
		t.Fatal("release by non-holder dropped the lease")
	}
	if err := f.ReleaseLease(ctx, name, "b"); err != nil {
		t.Fatal(err)
	}
	if !acquire("a") {
		t.Fatal("released lease not free")
	}
	// Leases are independent by name.
	if ok, _ := f.AcquireLease(ctx, events.LeaseName("wh_2"), "b", time.Minute); !ok {
		t.Fatal("other lease blocked")
	}
}

func concurrentLease(t *testing.T, f Fixture, _ *clock) {
	const n = 12
	var wg sync.WaitGroup
	won := make(chan string, n)
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			holder := string(rune('a' + i))
			ok, err := f.AcquireLease(context.Background(), "gc:idempotency", holder, time.Minute)
			if err != nil {
				errs <- err
				return
			}
			if ok {
				won <- holder
			}
		}(i)
	}
	wg.Wait()
	close(won)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if len(won) != 1 {
		t.Fatalf("%d holders won one lease", len(won))
	}
}

func jsonEqual(t *testing.T, what string, got, want json.RawMessage) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: %v (%s)", what, err, got)
	}
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatal(err)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if !bytes.Equal(gb, wb) {
		t.Fatalf("%s = %s, want %s", what, got, want)
	}
}

// Mem adapts events.MemStore to Fixture.
func Mem(now func() time.Time) Fixture { return memFixture{events.NewMemStore(now)} }

type memFixture struct{ *events.MemStore }

func (m memFixture) Append(_ testing.TB, ev events.OutboxEvent) events.OutboxEvent {
	return m.MemStore.Append(ev)
}
func (m memFixture) PutWebhook(_ testing.TB, h events.Webhook) { m.MemStore.PutWebhook(h) }
func (m memFixture) DeleteWebhook(_ testing.TB, id string)     { m.MemStore.DeleteWebhook(id) }
func (m memFixture) Webhook(_ testing.TB, id string) (events.Webhook, bool) {
	return m.MemStore.Webhook(id)
}
func (m memFixture) MaxEventID(testing.TB) int64 { return m.MemStore.MaxEventID() }

func (m memFixture) Begin(_ testing.TB, ev events.OutboxEvent) (int64, func()) {
	tx := m.MemStore.Begin()
	return tx.ID(), func() { tx.Commit(ev) }
}
