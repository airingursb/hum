package pgcore

import (
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// 6.7: outbox rows are written under the advisory lock store.AppendOutbox
// takes, so a transaction that took an event_id commits before the next
// one takes a higher id, and an events cursor cannot pass an id that is
// not visible yet.
func TestOutboxTakesTheStoreLock(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	ag := e.agent("/kb/")
	if outboxLock != 0x68756d6f75746278 { // internal/store.outboxLock, "humoutbx"
		t.Fatalf("outboxLock %x", outboxLock)
	}
	var before int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM outbox`).Scan(&before))

	// another writer (the store, or a slow pgcore transaction) holds the lock
	hold, err := e.pool.Begin(e.ctx)
	must(t, err)
	defer func() { _ = hold.Rollback(e.ctx) }()
	_, err = hold.Exec(e.ctx, `SELECT pg_advisory_xact_lock($1)`, outboxLock)
	must(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := e.svc.OpenDraft(e.ctx, ag, core.OpenDraftRequest{Title: "waits for the outbox"})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("open draft finished while the outbox lock was held: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	var n int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM outbox`).Scan(&n))
	if n != before {
		t.Fatalf("outbox rows %d while locked, want %d", n, before)
	}
	must(t, hold.Rollback(e.ctx))
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("open draft still waiting after the lock was released")
	}
	var typ string
	must(t, e.pool.QueryRow(e.ctx, `SELECT type FROM outbox ORDER BY event_id DESC LIMIT 1`).Scan(&typ))
	if typ != string(core.EventDraftCreated) {
		t.Fatalf("last event %s", typ)
	}
}
