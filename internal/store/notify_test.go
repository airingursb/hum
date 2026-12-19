package store_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

func TestListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := pgtest.New(t)
	s := store.NewEventStore(db.Pool)

	var b [4]byte
	_, _ = rand.Read(b[:])
	app := "hum-listener-test-" + hex.EncodeToString(b[:])
	got := make(chan int64, 64)
	l := store.NewListener(db.Pool, store.NotifierFunc(func(id int64) { got <- id }),
		store.WithApplicationName(app), store.WithReconnectBackoff(10*time.Millisecond, 50*time.Millisecond))
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()

	expect := func(want int64) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case id := <-got:
				if id == want {
					return
				}
				// Other tests in the same database notify on the same
				// channel; skip their ids.
			case <-deadline:
				t.Fatalf("no notification %d", want)
			}
		}
	}
	expect(0) // connected: catch up

	ev, err := s.Append(context.Background(), events.OutboxEvent{Type: "draft.created", Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	expect(ev.EventID)

	// A rolled-back transaction notifies nobody.
	tx, _ := db.Pool.Begin(context.Background())
	rolled, err := store.AppendOutbox(context.Background(), tx, events.OutboxEvent{Type: "draft.created"})
	if err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(context.Background())

	// Kill the listener's backend: it reconnects and asks for a catch-up.
	if _, err := db.Pool.Exec(context.Background(),
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = $1`, app); err != nil {
		t.Fatal(err)
	}
	expect(0)
	ev2, err := s.Append(context.Background(), events.OutboxEvent{Type: "draft.created", Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	expect(ev2.EventID)
	for len(got) > 0 {
		if id := <-got; id == rolled.EventID {
			t.Fatalf("rolled-back event %d was notified", id)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestNotifiers(t *testing.T) {
	var a, b []int64
	n := store.Notifiers{
		store.NotifierFunc(func(id int64) { a = append(a, id) }),
		store.NotifierFunc(func(id int64) { b = append(b, id) }),
	}
	n.Notify(7)
	if len(a) != 1 || len(b) != 1 || a[0] != 7 || b[0] != 7 {
		t.Fatalf("a=%v b=%v", a, b)
	}
}

// TestListenerWakesDispatcher is the humd wiring: LISTEN on hum_events wakes
// the webhook dispatcher, which otherwise only polls (here: hourly).
func TestListenerWakesDispatcher(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := pgtest.New(t)
	s := store.NewEventStore(db.Pool)

	delivered := make(chan []byte, 4)
	srv := newHookReceiver(t, func(body []byte) int { delivered <- body; return 200 })
	if err := s.PutWebhook(ctx, events.Webhook{HookID: "wh_1", KeyID: "k_1", URL: srv.URL, SecretEnc: []byte("secret"), Owner: "user:ann"}); err != nil {
		t.Fatal(err)
	}
	d, err := events.New(events.Config{
		Store:      s,
		OpenSecret: func(b []byte) ([]byte, error) { return b, nil },
		Access:     allowAllAccess{}, AllowHTTP: true, AllowInternal: true,
		PollInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = d.Run(ctx) }()
	go func() { _ = store.NewListener(db.Pool, d).Run(ctx) }()

	time.Sleep(200 * time.Millisecond) // let both start and drain the empty outbox
	if _, err := s.Append(ctx, events.OutboxEvent{Type: "changeset.merged", Payload: json.RawMessage(`{"seq":1}`)}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		t.Fatal("event not delivered after NOTIFY")
	}
}
