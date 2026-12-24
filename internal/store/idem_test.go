package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/api/idemtest"
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

func TestPGIdemStoreContract(t *testing.T) {
	idemtest.Run(t, func(t *testing.T, now func() time.Time) api.IdemStore {
		return store.NewIdemStore(pgtest.New(t).Pool, store.WithClock(now))
	})
}

func TestPGIdemStoreDBClock(t *testing.T) {
	ctx := context.Background()
	s := store.NewIdemStore(pgtest.New(t).Pool)
	rec := api.IdemRecord{ScopeHash: []byte("scope"), Principal: "user:a", Method: "POST", Route: "/r", Key: "k", RequestSHA256: []byte("h")}
	got, ok, err := s.Reserve(ctx, rec, core.IdempotencyLease)
	if err != nil || !ok {
		t.Fatalf("Reserve = %v, %v", ok, err)
	}
	if d := got.LockedUntil.Sub(got.CreatedAt); d != core.IdempotencyLease {
		t.Fatalf("lease = %s", d)
	}
	if time.Since(got.CreatedAt) > time.Minute || time.Since(got.CreatedAt) < -time.Minute {
		t.Fatalf("created_at %v is not the database's now", got.CreatedAt)
	}
	if err := s.Complete(ctx, rec.ScopeHash, got.LockedUntil, 201, []byte(`{"b":1,"a":2}`)); err != nil {
		t.Fatal(err)
	}
	if r, ok, _ := s.Reserve(ctx, rec, core.IdempotencyLease); ok || string(r.Response) != `{"b":1,"a":2}` {
		t.Fatalf("replay = %v %q", ok, r.Response)
	}
}

func TestFinishIdempotencyInTx(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	s := store.NewIdemStore(db.Pool)
	rec := api.IdemRecord{ScopeHash: []byte("scope"), Principal: "user:a", Method: "POST", Route: "/r", Key: "k", RequestSHA256: []byte("h")}
	got, _, err := s.Reserve(ctx, rec, core.IdempotencyLease)
	if err != nil {
		t.Fatal(err)
	}

	// Rolled back with the business change: still in progress.
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishIdempotency(ctx, tx, rec.ScopeHash, 200, []byte(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(ctx)
	if r, _, _ := s.Reserve(ctx, rec, core.IdempotencyLease); r.State != api.IdemInProgress {
		t.Fatalf("rolled-back finish landed: %+v", r)
	}

	tx, _ = db.Pool.Begin(ctx)
	if err := store.FinishIdempotency(ctx, tx, rec.ScopeHash, 200, []byte(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// The HTTP layer's Complete afterwards is a no-op.
	if err := s.Complete(ctx, rec.ScopeHash, got.LockedUntil, 500, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := s.Reserve(ctx, rec, core.IdempotencyLease); r.State != api.IdemDone || r.StatusCode != 200 || string(r.Response) != `{"x":1}` {
		t.Fatalf("after finish: %+v", r)
	}
}

func TestPurgeIdempotency(t *testing.T) {
	ctx := context.Background()
	clk := idemtest.NewClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	s := store.NewIdemStore(pgtest.New(t).Pool, store.WithClock(clk.Now))
	for _, k := range []string{"old1", "old2"} {
		if _, _, err := s.Reserve(ctx, api.IdemRecord{ScopeHash: []byte(k), Principal: "p", Method: "POST", Route: "/r", Key: k, RequestSHA256: []byte("h")}, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	clk.Add(core.IdempotencyTTL + time.Hour)
	if _, _, err := s.Reserve(ctx, api.IdemRecord{ScopeHash: []byte("new"), Principal: "p", Method: "POST", Route: "/r", Key: "new", RequestSHA256: []byte("h")}, time.Minute); err != nil {
		t.Fatal(err)
	}
	n, err := s.PurgeIdempotency(ctx)
	if err != nil || n != 2 {
		t.Fatalf("purged %d, %v", n, err)
	}
}

// A placeholder that is no longer this request's to finish: deleted (the
// HTTP layer released it, or the purge took it) or already done by another
// attempt with the same key. FinishIdempotency must fail so the business
// transaction rolls back; committing it would leave a write whose reply was
// never stored, and the retry would run it again (#60).
func TestFinishIdempotencyLostPlaceholder(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	s := store.NewIdemStore(db.Pool)

	gone := api.IdemRecord{ScopeHash: []byte("gone"), Principal: "user:a", Method: "POST", Route: "/r", Key: "gone", RequestSHA256: []byte("h")}
	got, _, err := s.Reserve(ctx, gone, core.IdempotencyLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Release(ctx, gone.ScopeHash, got.LockedUntil); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishIdempotency(ctx, db.Pool, gone.ScopeHash, 200, []byte(`{"x":1}`)); !isCode(err, apierr.IdemInProgress) {
		t.Fatalf("finish on a deleted placeholder: %v, want IDEM_IN_PROGRESS", err)
	}

	done := api.IdemRecord{ScopeHash: []byte("done"), Principal: "user:a", Method: "POST", Route: "/r", Key: "done", RequestSHA256: []byte("h")}
	if _, _, err := s.Reserve(ctx, done, core.IdempotencyLease); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishIdempotency(ctx, db.Pool, done.ScopeHash, 201, []byte(`{"first":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishIdempotency(ctx, db.Pool, done.ScopeHash, 201, []byte(`{"second":true}`)); !isCode(err, apierr.IdemInProgress) {
		t.Fatalf("finish on a done placeholder: %v, want IDEM_IN_PROGRESS", err)
	}
	if r, _, _ := s.Reserve(ctx, done, core.IdempotencyLease); r.State != api.IdemDone || string(r.Response) != `{"first":true}` {
		t.Fatalf("first reply overwritten: %+v", r)
	}
}
