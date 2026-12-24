package api

import (
	"context"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// After Drain, /readyz answers 503 (the load balancer takes the instance
// out) while /healthz and the API keep answering.
func TestDrainReadyz(t *testing.T) {
	h := newHarness(t)
	if h.srv.Draining() {
		t.Fatal("draining before Drain")
	}
	h.srv.Drain()
	h.srv.Drain() // idempotent
	if !h.srv.Draining() {
		t.Fatal("not draining after Drain")
	}
	h.do("GET", "/readyz", "", "", nil).errObj(t, 503, apierr.Unavailable)
	if r := h.do("GET", "/healthz", "", "", nil); r.status != 200 {
		t.Fatalf("healthz while draining: %d %s", r.status, r.body)
	}
	if r := h.do("GET", "/api/v1/refs", secretReadOnly, "", nil); r.status != 200 {
		t.Fatalf("API while draining: %d %s", r.status, r.body)
	}
}

// A GET /events?wait= that is waiting returns an empty page at its cursor
// as soon as the server drains; one that arrives while draining does not
// wait at all.
func TestDrainEndsEventWait(t *testing.T) {
	h, ff := newFeatureHarness(t)
	started := make(chan struct{}, 2)
	var waits []time.Duration
	ff.listEventsCtx = func(ctx context.Context, _ core.Caller, q EventQuery) (EventPage, error) {
		waits = append(waits, q.Wait)
		started <- struct{}{}
		if q.Wait == 0 {
			return EventPage{NextAfter: q.After}, nil
		}
		<-ctx.Done()
		return EventPage{}, ctx.Err()
	}
	type result struct {
		status int
		body   string
	}
	done := make(chan result, 1)
	go func() {
		r := h.do("GET", "/api/v1/events?after=5&wait=60", secretReadOnly, "", nil)
		done <- result{r.status, string(r.body)}
	}()
	<-started
	t0 := time.Now()
	h.srv.Drain()
	var r result
	select {
	case r = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("event wait did not end on Drain")
	}
	if r.status != 200 || time.Since(t0) > 2*time.Second {
		t.Fatalf("drained wait: %d %s after %s", r.status, r.body, time.Since(t0))
	}
	m := h.do("GET", "/api/v1/events?after=5&wait=60", secretReadOnly, "", nil).json(t)
	if m["next_after"] != float64(5) || len(m["events"].([]any)) != 0 || len(waits) != 2 || waits[1] != 0 {
		t.Fatalf("while draining: %v waits %v", m, waits)
	}
}
