// Package idemtest is the contract every api.IdemStore must pass: the
// in-memory store in internal/api and the PostgreSQL store in internal/store
// run the same cases.
package idemtest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
)

// Clock is a settable clock handed to the store under test.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// NewClock returns a clock reading t.
func NewClock(t time.Time) *Clock { return &Clock{t: t} }

// Now returns the current test time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Add moves the clock forward.
func (c *Clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// NewStore returns an empty store that reads time from now.
type NewStore func(t *testing.T, now func() time.Time) api.IdemStore

const lease = core.IdempotencyLease

// Run runs every case, each on a fresh store.
func Run(t *testing.T, newStore NewStore) {
	cases := []struct {
		name string
		fn   func(*testing.T, api.IdemStore, *Clock)
	}{
		{"ReserveNew", reserveNew},
		{"ReserveLive", reserveLive},
		{"TakeOverExpiredLease", takeOver},
		{"CompleteAndReplay", completeAndReplay},
		{"StaleLeaseCannotWrite", staleLease},
		{"Release", release},
		{"ExpiredRecordIsAbsent", expiredRecord},
		{"ScopesAreIndependent", scopes},
		{"ConcurrentReserve", concurrentReserve},
		{"Renew", renew},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Whole seconds, so stores that keep microseconds return the
			// same instants.
			clk := NewClock(time.Date(2026, 12, 19, 9, 30, 0, 0, time.UTC))
			c.fn(t, newStore(t, clk.Now), clk)
		})
	}
}

func record(key, body string) api.IdemRecord {
	sum := sha256.Sum256([]byte(body))
	return api.IdemRecord{
		ScopeHash:     api.ScopeHash("user:ann", "POST", "/api/v1/drafts", key),
		Principal:     "user:ann",
		Method:        "POST",
		Route:         "/api/v1/drafts",
		Key:           key,
		RequestSHA256: sum[:],
	}
}

func mustReserve(t *testing.T, s api.IdemStore, rec api.IdemRecord, wantReserved bool) api.IdemRecord {
	t.Helper()
	got, reserved, err := s.Reserve(context.Background(), rec, lease)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if reserved != wantReserved {
		t.Fatalf("Reserve reserved = %v, want %v (row %+v)", reserved, wantReserved, got)
	}
	return got
}

func reserveNew(t *testing.T, s api.IdemStore, clk *Clock) {
	rec := record("k1", `{"a":1}`)
	got := mustReserve(t, s, rec, true)
	if got.State != api.IdemInProgress || !got.LockedUntil.Equal(clk.Now().Add(lease)) || !got.CreatedAt.Equal(clk.Now()) {
		t.Fatalf("new row = %+v", got)
	}
	if !bytes.Equal(got.ScopeHash, rec.ScopeHash) || got.Principal != rec.Principal || got.Method != rec.Method ||
		got.Route != rec.Route || got.Key != rec.Key || !bytes.Equal(got.RequestSHA256, rec.RequestSHA256) {
		t.Fatalf("fields not kept: %+v", got)
	}
	if got.StatusCode != 0 || len(got.Response) != 0 {
		t.Fatalf("new row has a result: %+v", got)
	}
}

func reserveLive(t *testing.T, s api.IdemStore, clk *Clock) {
	rec := record("k1", `{"a":1}`)
	first := mustReserve(t, s, rec, true)
	clk.Add(lease / 2)
	// Same request while the first holder is alive: not reserved, row as is.
	got := mustReserve(t, s, rec, false)
	if got.State != api.IdemInProgress || !got.LockedUntil.Equal(first.LockedUntil) {
		t.Fatalf("live row changed: %+v", got)
	}
	// Other body under the same key: not reserved; the caller sees the
	// stored request hash differs (IDEM_KEY_REUSED).
	other := record("k1", `{"a":2}`)
	got = mustReserve(t, s, other, false)
	if !bytes.Equal(got.RequestSHA256, rec.RequestSHA256) {
		t.Fatalf("row request hash = %x", got.RequestSHA256)
	}
}

func takeOver(t *testing.T, s api.IdemStore, clk *Clock) {
	ctx := context.Background()
	rec := record("k1", `{"a":1}`)
	first := mustReserve(t, s, rec, true)
	clk.Add(lease + time.Second)

	// Another body cannot take over a dead holder's row.
	mustReserve(t, s, record("k1", `{"a":2}`), false)

	second := mustReserve(t, s, rec, true)
	if !second.LockedUntil.Equal(clk.Now().Add(lease)) || !second.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("taken-over row = %+v", second)
	}
	// The dead holder's late Complete must not overwrite the new holder.
	if err := s.Complete(ctx, rec.ScopeHash, first.LockedUntil, 201, []byte(`{"old":true}`)); err != nil {
		t.Fatal(err)
	}
	if got := mustReserve(t, s, rec, false); got.State != api.IdemInProgress {
		t.Fatalf("stale Complete landed: %+v", got)
	}
	if err := s.Complete(ctx, rec.ScopeHash, second.LockedUntil, 201, []byte(`{"new":true}`)); err != nil {
		t.Fatal(err)
	}
	if got := mustReserve(t, s, rec, false); got.State != api.IdemDone || string(got.Response) != `{"new":true}` {
		t.Fatalf("after Complete: %+v", got)
	}
}

func completeAndReplay(t *testing.T, s api.IdemStore, clk *Clock) {
	ctx := context.Background()
	rec := record("k1", `{"a":1}`)
	got := mustReserve(t, s, rec, true)
	// Bytes a JSON column would rewrite: key order, spacing, trailing newline.
	body := []byte("{\"seq\": 1043,  \"draft_id\":\"d_1\", \"a\":[1, 2]}\n")
	if err := s.Complete(ctx, rec.ScopeHash, got.LockedUntil, 201, body); err != nil {
		t.Fatal(err)
	}
	clk.Add(lease * 3) // a done row has no lease to expire
	done := mustReserve(t, s, rec, false)
	if done.State != api.IdemDone || done.StatusCode != 201 || !bytes.Equal(done.Response, body) {
		t.Fatalf("replay row = state %d status %d body %q", done.State, done.StatusCode, done.Response)
	}
	if !done.LockedUntil.IsZero() {
		t.Fatalf("done row keeps a lease: %v", done.LockedUntil)
	}
	// A 4xx is final too and is stored the same way.
	rec2 := record("k2", `{}`)
	got2 := mustReserve(t, s, rec2, true)
	if err := s.Complete(ctx, rec2.ScopeHash, got2.LockedUntil, 412, []byte(`{"error":{"code":"REV_MISMATCH"}}`)); err != nil {
		t.Fatal(err)
	}
	if d := mustReserve(t, s, rec2, false); d.StatusCode != 412 {
		t.Fatalf("4xx row = %+v", d)
	}
}

func staleLease(t *testing.T, s api.IdemStore, _ *Clock) {
	ctx := context.Background()
	rec := record("k1", `{"a":1}`)
	got := mustReserve(t, s, rec, true)
	wrong := got.LockedUntil.Add(time.Second)
	if err := s.Complete(ctx, rec.ScopeHash, wrong, 200, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(ctx, rec.ScopeHash, wrong); err != nil {
		t.Fatal(err)
	}
	if r := mustReserve(t, s, rec, false); r.State != api.IdemInProgress {
		t.Fatalf("wrong lease changed the row: %+v", r)
	}
	// Complete and Release on a done row do nothing.
	if err := s.Complete(ctx, rec.ScopeHash, got.LockedUntil, 200, []byte(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, rec.ScopeHash, got.LockedUntil, 500, []byte(`{"x":2}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(ctx, rec.ScopeHash, got.LockedUntil); err != nil {
		t.Fatal(err)
	}
	if r := mustReserve(t, s, rec, false); r.State != api.IdemDone || string(r.Response) != `{"x":1}` {
		t.Fatalf("done row changed: %+v", r)
	}
	// Unknown scope: no error.
	if err := s.Complete(ctx, []byte("nope"), got.LockedUntil, 200, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(ctx, []byte("nope"), got.LockedUntil); err != nil {
		t.Fatal(err)
	}
}

func release(t *testing.T, s api.IdemStore, clk *Clock) {
	ctx := context.Background()
	rec := record("k1", `{"a":1}`)
	got := mustReserve(t, s, rec, true)
	if err := s.Release(ctx, rec.ScopeHash, got.LockedUntil); err != nil {
		t.Fatal(err)
	}
	// Gone: a retry with the same key (even another body) runs again.
	clk.Add(time.Second)
	again := mustReserve(t, s, record("k1", `{"a":9}`), true)
	if !again.CreatedAt.Equal(clk.Now()) {
		t.Fatalf("released row not replaced: %+v", again)
	}
}

func expiredRecord(t *testing.T, s api.IdemStore, clk *Clock) {
	ctx := context.Background()
	rec := record("k1", `{"a":1}`)
	got := mustReserve(t, s, rec, true)
	if err := s.Complete(ctx, rec.ScopeHash, got.LockedUntil, 201, []byte(`{"seq":1}`)); err != nil {
		t.Fatal(err)
	}
	clk.Add(core.IdempotencyTTL - time.Second)
	if r := mustReserve(t, s, rec, false); r.State != api.IdemDone {
		t.Fatalf("row expired early: %+v", r)
	}
	clk.Add(2 * time.Second)
	other := record("k1", `{"a":2}`)
	fresh := mustReserve(t, s, other, true)
	if fresh.State != api.IdemInProgress || !fresh.CreatedAt.Equal(clk.Now()) ||
		!bytes.Equal(fresh.RequestSHA256, other.RequestSHA256) || fresh.StatusCode != 0 || len(fresh.Response) != 0 {
		t.Fatalf("expired row not replaced: %+v", fresh)
	}
}

func scopes(t *testing.T, s api.IdemStore, _ *Clock) {
	a := record("same-key", `{}`)
	b := a
	b.Principal = "user:bob"
	b.ScopeHash = api.ScopeHash("user:bob", "POST", "/api/v1/drafts", "same-key")
	mustReserve(t, s, a, true)
	mustReserve(t, s, b, true)
}

func concurrentReserve(t *testing.T, s api.IdemStore, _ *Clock) {
	rec := record("race", `{}`)
	const n = 16
	var wg sync.WaitGroup
	results := make(chan bool, n)
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := s.Reserve(context.Background(), rec, lease)
			if err != nil {
				errs <- err
				return
			}
			results <- ok
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	won := 0
	for ok := range results {
		if ok {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("%d of %d concurrent Reserve calls won", won, n)
	}
}

// renew: the holder moves its lease and the new locked_until is the token
// from then on; a renewed row is not taken over when the old lease would
// have ended; a stale token, a done row or a missing row renew nothing.
func renew(t *testing.T, s api.IdemStore, clk *Clock) {
	ctx := context.Background()
	rec := record("k1", `{"a":1}`)
	first := mustReserve(t, s, rec, true)
	clk.Add(lease / 2)
	next, ok, err := s.Renew(ctx, rec.ScopeHash, first.LockedUntil, lease)
	if err != nil || !ok || !next.Equal(clk.Now().Add(lease)) {
		t.Fatalf("Renew = %v %v %v", next, ok, err)
	}
	if _, ok, _ := s.Renew(ctx, rec.ScopeHash, first.LockedUntil, lease); ok {
		t.Fatal("renewed with the old token")
	}
	clk.Add(lease/2 + time.Second) // past the first lease, inside the renewed one
	if got := mustReserve(t, s, rec, false); !got.LockedUntil.Equal(next) {
		t.Fatalf("renewed row = %+v", got)
	}
	if err := s.Complete(ctx, rec.ScopeHash, next, 200, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if got := mustReserve(t, s, rec, false); got.State != api.IdemDone {
		t.Fatalf("Complete with the renewed token: %+v", got)
	}
	if _, ok, err := s.Renew(ctx, rec.ScopeHash, next, lease); ok || err != nil {
		t.Fatalf("renewed a done row: %v %v", ok, err)
	}
	missing := record("k2", `{}`)
	if _, ok, err := s.Renew(ctx, missing.ScopeHash, clk.Now(), lease); ok || err != nil {
		t.Fatalf("renewed a missing row: %v %v", ok, err)
	}
}
