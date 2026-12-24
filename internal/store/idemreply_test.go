package store_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
)

// crashWindow reserves an Idempotency-Key placeholder the way internal/api
// does and returns the core.Idempotency to hand to a store write. The test
// then never calls the HTTP layer's Complete, as if the process died right
// after the store's transaction committed (D21).
type crashWindow struct {
	t     *testing.T
	idem  *store.IdemStore
	rec   api.IdemRecord
	lease api.IdemRecord
}

func newCrashWindow(t *testing.T, s *store.IdemStore, key string, status int) (*crashWindow, *core.Idempotency) {
	t.Helper()
	rec := api.IdemRecord{ScopeHash: []byte("scope-" + key), Principal: "user:admin", Method: "POST",
		Route: "/api/v1/x", Key: key, RequestSHA256: []byte("req-" + key)}
	got, ok, err := s.Reserve(context.Background(), rec, core.IdempotencyLease)
	if err != nil || !ok {
		t.Fatalf("reserve %s: %v %v", key, ok, err)
	}
	cw := &crashWindow{t: t, idem: s, rec: rec, lease: got}
	return cw, &core.Idempotency{Key: key, ScopeHash: rec.ScopeHash,
		Encode: func(result any, err error) (int, []byte, error) {
			if err != nil {
				return 0, nil, err
			}
			if status == 204 {
				return status, nil, nil
			}
			b, merr := json.Marshal(result)
			return status, b, merr
		}}
}

// replay is the retry with the same key: the placeholder must already be
// done and answer with the stored reply.
func (cw *crashWindow) replay() api.IdemRecord {
	cw.t.Helper()
	got, reserved, err := cw.idem.Reserve(context.Background(), cw.rec, core.IdempotencyLease)
	if err != nil {
		cw.t.Fatal(err)
	}
	if reserved || got.State != api.IdemDone {
		cw.t.Fatalf("retry of %s: reserved=%v state=%v, want the stored reply", cw.rec.Key, reserved, got.State)
	}
	return got
}

// pending checks that nothing was stored (the write failed and rolled back).
func (cw *crashWindow) pending() {
	cw.t.Helper()
	got, reserved, err := cw.idem.Reserve(context.Background(), cw.rec, core.IdempotencyLease)
	if err != nil || reserved || got.State != api.IdemInProgress {
		cw.t.Fatalf("%s: reserved=%v state=%v err=%v, want still in progress", cw.rec.Key, reserved, got.State, err)
	}
}

// complete is the HTTP layer's own settle step, which must be a no-op once
// the store wrote the reply.
func (cw *crashWindow) complete(status int, body []byte) {
	cw.t.Helper()
	if err := cw.idem.Complete(context.Background(), cw.rec.ScopeHash, cw.lease.LockedUntil, status, body); err != nil {
		cw.t.Fatal(err)
	}
}

// lose drops the placeholder before the store's write, as when the HTTP
// layer released it or another attempt took the key over and finished.
func (cw *crashWindow) lose() {
	cw.t.Helper()
	if err := cw.idem.Release(context.Background(), cw.rec.ScopeHash, cw.lease.LockedUntil); err != nil {
		cw.t.Fatal(err)
	}
}
