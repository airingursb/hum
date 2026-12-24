package api

import (
	"context"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// blockOpenDraft makes POST /drafts wait in core until release is closed.
func blockOpenDraft(h *harness) (entered, release chan struct{}) {
	entered, release = make(chan struct{}, 1), make(chan struct{})
	h.core.openDraft = func(c core.Caller, req core.OpenDraftRequest) (core.OpenDraftResult, error) {
		entered <- struct{}{}
		<-release
		return core.OpenDraftResult{Draft: core.Draft{ID: draftID, State: core.DraftOpen, ExpiresAt: t0}}, nil
	}
	return entered, release
}

// With IdemWait, a retry that arrives while the first request with its key
// still runs waits and then replays that request's result: no 409, and core
// runs once.
func TestIdemWaitReplays(t *testing.T) {
	h := newHarness(t)
	h.srv.idemWait = 5 * time.Second
	entered, release := blockOpenDraft(h)
	body := map[string]any{"title": "t", "paths": []string{"/hum/"}}
	first := make(chan resp, 1)
	go func() { first <- h.do("POST", "/api/v1/drafts", secretAdmin, "k", body) }()
	<-entered
	second := make(chan resp, 1)
	go func() { second <- h.do("POST", "/api/v1/drafts", secretAdmin, "k", body) }()
	time.Sleep(300 * time.Millisecond)
	close(release)
	if r := <-first; r.status != 201 {
		t.Fatalf("first: %d %s", r.status, r.body)
	}
	r := <-second
	if r.status != 201 || r.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("second: %d %v %s", r.status, r.header, r.body)
	}
	if n := h.core.count("OpenDraft"); n != 1 {
		t.Fatalf("core ran %d times", n)
	}
}

// A placeholder left by a process that was killed: a retry waits for its
// lease to run out, takes it over and runs.
func TestIdemWaitTakesOver(t *testing.T) {
	h := newHarness(t)
	h.srv.idemWait = 5 * time.Second
	openDraftOK(h)
	body := []byte(`{"title":"t","paths":["/hum/"]}`)
	scope := ScopeHash("user:alice", "POST", "/api/v1/drafts", "dead")
	if _, ok, _ := h.idem.Reserve(context.Background(), IdemRecord{ScopeHash: scope, RequestSHA256: RequestHash("/api/v1/drafts", nil, body)}, core.IdempotencyLease); !ok {
		t.Fatal("reserve")
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		h.advance(core.IdempotencyLease + time.Second)
	}()
	r := h.do("POST", "/api/v1/drafts", secretAdmin, "dead", body)
	if r.status != 201 || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("takeover: %d %v %s", r.status, r.header, r.body)
	}
}

// While draining, a write does not wait for another request with its key:
// it answers 409 at once.
func TestIdemWaitNotWhileDraining(t *testing.T) {
	h := newHarness(t)
	h.srv.idemWait = 30 * time.Second
	entered, release := blockOpenDraft(h)
	defer close(release)
	body := map[string]any{"title": "t", "paths": []string{"/hum/"}}
	go h.do("POST", "/api/v1/drafts", secretAdmin, "k", body)
	<-entered
	h.srv.Drain()
	t0 := time.Now()
	h.do("POST", "/api/v1/drafts", secretAdmin, "k", body).errObj(t, 409, apierr.IdemInProgress)
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("waited %s while draining", d)
	}
}

// A slow write keeps its placeholder: the lease is renewed while core
// runs, so a retry well past the first lease still answers 409 instead of
// taking over and running the write a second time.
func TestIdemLeaseRenewedWhileRunning(t *testing.T) {
	h := newHarness(t)
	h.srv.idemRenewEvery = 20 * time.Millisecond
	entered, release := blockOpenDraft(h)
	body := map[string]any{"title": "t", "paths": []string{"/hum/"}}
	first := make(chan resp, 1)
	go func() { first <- h.do("POST", "/api/v1/drafts", secretAdmin, "slow", body) }()
	<-entered
	for i := 0; i < 4; i++ {
		h.advance(core.IdempotencyLease / 2)
		time.Sleep(100 * time.Millisecond) // a few renewals at the new time
	}
	// Two leases have passed since the reserve.
	h.do("POST", "/api/v1/drafts", secretAdmin, "slow", body).errObj(t, 409, apierr.IdemInProgress)
	close(release)
	if r := <-first; r.status != 201 {
		t.Fatalf("first: %d %s", r.status, r.body)
	}
	if r := h.do("POST", "/api/v1/drafts", secretAdmin, "slow", body); r.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("after finish: %d %v", r.status, r.header)
	}
	if n := h.core.count("OpenDraft"); n != 1 {
		t.Fatalf("core ran %d times", n)
	}
}
