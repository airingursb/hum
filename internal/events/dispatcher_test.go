package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

var testSecret = []byte("whsec_0123456789")

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 20, 7, 31, 2, 114e6, time.UTC)} }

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

type delivery struct {
	id      int64
	typ     string
	attempt int
	sigErr  error
	body    []byte
}

// receiver is an httptest server that records every request and answers with
// the status respond returns (200 when respond is nil).
type receiver struct {
	*httptest.Server
	mu      sync.Mutex
	got     []delivery
	respond func(n int, d delivery) int
}

func newReceiver(t *testing.T, now func() time.Time, respond func(n int, d delivery) int) *receiver {
	t.Helper()
	r := &receiver{respond: respond}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		id, _ := strconv.ParseInt(req.Header.Get(HeaderEventID), 10, 64)
		att, _ := strconv.Atoi(req.Header.Get(HeaderAttempt))
		d := delivery{
			id:      id,
			typ:     req.Header.Get(HeaderEventType),
			attempt: att,
			sigErr:  Verify(req.Header.Get(HeaderSignature), body, testSecret, now(), 0),
			body:    body,
		}
		r.mu.Lock()
		r.got = append(r.got, d)
		n := len(r.got)
		r.mu.Unlock()
		status := http.StatusOK
		if r.respond != nil {
			status = r.respond(n, d)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) deliveries() []delivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]delivery(nil), r.got...)
}

func identity(enc []byte) ([]byte, error) { return enc, nil }

// allowAll is an Access that sends every event unchanged.
type allowAll struct{}

func (allowAll) Visible(_ context.Context, _ Webhook, ev OutboxEvent) (OutboxEvent, bool, error) {
	return ev, true, nil
}

func newDispatcher(t *testing.T, st Store, clk *clock, tweak func(*Config)) *Dispatcher {
	t.Helper()
	// The receivers are httptest servers on http://127.0.0.1.
	cfg := Config{Store: st, OpenSecret: identity, Access: allowAll{}, Now: clk.Now, Holder: "test",
		AllowHTTP: true, AllowInternal: true}
	if tweak != nil {
		tweak(&cfg)
	}
	d, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func appendMerged(m *MemStore, paths ...string) OutboxEvent {
	return m.Append(OutboxEvent{
		Type:    core.EventChangesetMerged,
		Paths:   paths,
		Actor:   json.RawMessage(`{"principal":"user:alice"}`),
		Payload: json.RawMessage(`{"ref":"main","seq":1}`),
	})
}

func hookRow(m *MemStore, id, url string) Webhook {
	h := Webhook{HookID: id, KeyID: "k_1", URL: url, SecretEnc: testSecret, Owner: "user:alice", Cursor: m.MaxEventID()}
	m.PutWebhook(h)
	return h
}

func ids(ds []delivery) []int64 {
	out := make([]int64, len(ds))
	for i, d := range ds {
		out[i] = d.id
	}
	return out
}

func equalIDs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestOrderedDelivery(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	appendMerged(m, "/app/old.go") // before the hook: not backfilled
	rcv := newReceiver(t, clk.Now, nil)
	hookRow(m, "wh_1", rcv.URL)
	for i := 0; i < 5; i++ {
		appendMerged(m, "/app/a.go")
	}
	d := newDispatcher(t, m, clk, func(c *Config) { c.BatchSize = 2 }) // several outbox reads

	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got := rcv.deliveries()
	if want := []int64{2, 3, 4, 5, 6}; !equalIDs(ids(got), want) {
		t.Fatalf("delivered %v, want %v", ids(got), want)
	}
	for _, g := range got {
		if g.sigErr != nil {
			t.Fatalf("event %d: signature: %v", g.id, g.sigErr)
		}
		if g.attempt != 1 || g.typ != "changeset.merged" {
			t.Fatalf("event %d: attempt %d type %q", g.id, g.attempt, g.typ)
		}
		var env struct {
			ID     int64           `json:"id"`
			Type   string          `json:"type"`
			Schema int             `json:"schema"`
			At     string          `json:"at"`
			Actor  json.RawMessage `json:"actor"`
			Data   json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(g.body, &env); err != nil {
			t.Fatal(err)
		}
		if env.ID != g.id || env.Type != g.typ || env.Schema != 1 || env.At != "2026-12-20T07:31:02.114Z" ||
			string(env.Actor) != `{"principal":"user:alice"}` || string(env.Data) != `{"ref":"main","seq":1}` {
			t.Fatalf("envelope = %s", g.body)
		}
	}
	h, _ := m.Webhook("wh_1")
	if h.Cursor != 6 || h.State != HookActive || h.Attempts != 0 || h.LastStatus != 200 || h.LastError != "" {
		t.Fatalf("row = %+v", h)
	}

	// Caught up: nothing more is sent.
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(rcv.deliveries()); n != 5 {
		t.Fatalf("redelivered: %d requests", n)
	}
}

func TestFilteringByTypeAndPrefix(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	rcv := newReceiver(t, clk.Now, nil)
	h := hookRow(m, "wh_1", rcv.URL)
	h.Types = []core.EventType{core.EventChangesetMerged}
	h.Prefixes = []string{"/app/"}
	m.PutWebhook(h)

	appendMerged(m, "/app/a.go")                                                       // 1 yes
	appendMerged(m, "/docs/a.md")                                                      // 2 other prefix
	m.Append(OutboxEvent{Type: core.EventDraftConflict, Paths: []string{"/app/a.go"}}) // 3 other type
	appendMerged(m, "/docs/b.md", "/app/b.go")                                         // 4 yes
	appendMerged(m, "/docs/c.md")                                                      // 5 trailing skip

	d := newDispatcher(t, m, clk, nil)
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := ids(rcv.deliveries()), []int64{1, 4}; !equalIDs(got, want) {
		t.Fatalf("delivered %v, want %v", got, want)
	}
	if row, _ := m.Webhook("wh_1"); row.Cursor != 5 {
		t.Fatalf("cursor = %d, want 5 (skipped events advance it)", row.Cursor)
	}
}

func TestRetryThenSuccess(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	rcv := newReceiver(t, clk.Now, func(n int, _ delivery) int {
		if n <= 2 {
			return http.StatusServiceUnavailable
		}
		return http.StatusNoContent
	})
	hookRow(m, "wh_1", rcv.URL)
	appendMerged(m, "/app/a.go")
	appendMerged(m, "/app/b.go")
	d := newDispatcher(t, m, clk, nil)

	step := func() {
		t.Helper()
		if err := d.DeliverOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}

	step()
	h, _ := m.Webhook("wh_1")
	if h.State != HookRetrying || h.Attempts != 1 || h.Cursor != 0 || h.LastStatus != 503 ||
		!h.NextAttemptAt.Equal(clk.Now().Add(DefaultBackoffBase)) || !strings.Contains(h.LastError, "503") {
		t.Fatalf("after first failure: %+v", h)
	}

	step() // not due yet: no request
	if n := len(rcv.deliveries()); n != 1 {
		t.Fatalf("retried before next_attempt_at: %d requests", n)
	}

	clk.Add(DefaultBackoffBase)
	step()
	h, _ = m.Webhook("wh_1")
	if h.Attempts != 2 || !h.NextAttemptAt.Equal(clk.Now().Add(2*DefaultBackoffBase)) {
		t.Fatalf("after second failure: %+v", h)
	}

	clk.Add(2 * DefaultBackoffBase)
	step()
	got := rcv.deliveries()
	type pair struct {
		id      int64
		attempt int
	}
	var seen []pair
	for _, g := range got {
		if g.sigErr != nil {
			t.Fatalf("signature on attempt %d: %v", g.attempt, g.sigErr)
		}
		seen = append(seen, pair{g.id, g.attempt})
	}
	want := []pair{{1, 1}, {1, 2}, {1, 3}, {2, 1}}
	if len(seen) != len(want) {
		t.Fatalf("requests %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("requests %v, want %v (later events wait for the failing one)", seen, want)
		}
	}
	h, _ = m.Webhook("wh_1")
	if h.State != HookActive || h.Cursor != 2 || h.Attempts != 0 || !h.NextAttemptAt.IsZero() || h.LastError != "" || h.LastStatus != 204 {
		t.Fatalf("after success: %+v", h)
	}
}

func TestBackoffCap(t *testing.T) {
	d := newDispatcher(t, NewMemStore(nil), newClock(), nil)
	want := map[int]time.Duration{
		0: 5 * time.Second, 1: 5 * time.Second, 2: 10 * time.Second, 3: 20 * time.Second,
		7: 320 * time.Second, 8: 10 * time.Minute, 9: 10 * time.Minute, 1000: 10 * time.Minute,
	}
	for n, w := range want {
		if got := d.Backoff(n); got != w {
			t.Errorf("Backoff(%d) = %s, want %s", n, got, w)
		}
	}

	// A hook that has failed many times waits exactly the cap.
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	rcv := newReceiver(t, clk.Now, func(int, delivery) int { return http.StatusInternalServerError })
	h := hookRow(m, "wh_1", rcv.URL)
	appendMerged(m, "/a")
	h.Attempts, h.State = 40, HookRetrying
	m.PutWebhook(h)
	d = newDispatcher(t, m, clk, nil)
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if g := rcv.deliveries(); len(g) != 1 || g[0].attempt != 41 {
		t.Fatalf("deliveries = %+v", g)
	}
	row, _ := m.Webhook("wh_1")
	if got := row.NextAttemptAt.Sub(clk.Now()); got != DefaultBackoffMax {
		t.Fatalf("next attempt in %s, want %s", got, DefaultBackoffMax)
	}
}

func TestSlowReceiverTimesOut(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) }) // runs first: unblock the handler
	hookRow(m, "wh_1", slow.URL)
	appendMerged(m, "/a")
	var logs bytes.Buffer
	d := newDispatcher(t, m, clk, func(c *Config) {
		c.Timeout = 50 * time.Millisecond
		c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})

	start := time.Now()
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("DeliverOnce took %s; timeout not applied", el)
	}
	h, _ := m.Webhook("wh_1")
	if h.State != HookRetrying || h.Cursor != 0 || h.Attempts != 1 || h.LastStatus != 0 || h.LastError != "delivery failed" {
		t.Fatalf("row = %+v", h)
	}
	if strings.Contains(h.LastError, slow.URL) {
		t.Fatalf("last_error leaks the URL: %q", h.LastError)
	}
	// The timeout itself is only in the log.
	if !strings.Contains(logs.String(), "webhook delivery timed out") {
		t.Fatalf("log = %q", logs.String())
	}
}

func TestPauseWhenEventStuckTooLong(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	rcv := newReceiver(t, clk.Now, func(int, delivery) int { return http.StatusBadGateway })
	hookRow(m, "wh_1", rcv.URL)
	ev := appendMerged(m, "/a")
	var paused []string
	d := newDispatcher(t, m, clk, func(c *Config) {
		c.OnPause = func(id, reason string) { paused = append(paused, id+": "+reason) }
	})

	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if h, _ := m.Webhook("wh_1"); h.State != HookRetrying {
		t.Fatalf("young event should retry, row = %+v", h)
	}

	clk.Add(DefaultPauseAfter)
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	h, _ := m.Webhook("wh_1")
	if h.State != HookPaused || h.Cursor != 0 || h.Attempts != 2 || h.LastStatus != 502 ||
		!strings.Contains(h.LastError, "event "+strconv.FormatInt(ev.EventID, 10)) {
		t.Fatalf("row = %+v", h)
	}
	if len(paused) != 1 || !strings.HasPrefix(paused[0], "wh_1: ") {
		t.Fatalf("OnPause calls = %q", paused)
	}

	clk.Add(time.Hour)
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(rcv.deliveries()); n != 2 {
		t.Fatalf("paused hook still delivered: %d requests", n)
	}
}

type fakeAccess struct{}

func (fakeAccess) Visible(_ context.Context, _ Webhook, ev OutboxEvent) (OutboxEvent, bool, error) {
	switch ev.EventID {
	case 1:
		return ev, false, nil // nothing the key can read
	case 2:
		ev.Payload = json.RawMessage(`{"ref":"main","seq":2,"files":[]}`) // redacted
		return ev, true, nil
	default:
		return ev, false, ErrKeyInactive
	}
}

func TestAccessFiltersAndPausesOnInactiveKey(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	rcv := newReceiver(t, clk.Now, nil)
	hookRow(m, "wh_1", rcv.URL)
	appendMerged(m, "/secret/a")
	appendMerged(m, "/app/a", "/secret/b")
	appendMerged(m, "/app/b")
	d := newDispatcher(t, m, clk, func(c *Config) { c.Access = fakeAccess{} })

	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got := rcv.deliveries()
	if len(got) != 1 || got[0].id != 2 || !strings.Contains(string(got[0].body), `"files":[]`) {
		t.Fatalf("deliveries = %+v", got)
	}
	h, _ := m.Webhook("wh_1")
	if h.State != HookPaused || h.Cursor != 2 || !strings.Contains(h.LastError, "revoked") {
		t.Fatalf("row = %+v", h)
	}
}

func TestRedirectIsAFailure(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	var hit atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Add(1) }))
	t.Cleanup(target.Close)
	rcv := newReceiver(t, clk.Now, nil)
	rcv.Config.Handler = http.RedirectHandler(target.URL, http.StatusTemporaryRedirect)
	hookRow(m, "wh_1", rcv.URL)
	appendMerged(m, "/a")
	d := newDispatcher(t, m, clk, nil)

	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	h, _ := m.Webhook("wh_1")
	if h.State != HookRetrying || h.LastStatus != http.StatusTemporaryRedirect || hit.Load() != 0 {
		t.Fatalf("row = %+v, redirect target hit %d times", h, hit.Load())
	}
}

func TestLeaseHeldByAnotherInstance(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	rcv := newReceiver(t, clk.Now, nil)
	hookRow(m, "wh_1", rcv.URL)
	appendMerged(m, "/a")
	if ok, _ := m.AcquireLease(ctx, LeaseName("wh_1"), "other", time.Minute); !ok {
		t.Fatal("setup lease")
	}
	d := newDispatcher(t, m, clk, nil)
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(rcv.deliveries()); n != 0 {
		t.Fatalf("delivered while another instance held the lease: %d", n)
	}
	clk.Add(2 * time.Minute) // other instance's lease expires
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(rcv.deliveries()); n != 1 {
		t.Fatalf("expired lease not taken over: %d requests", n)
	}
}

func TestHookDeletedDuringDelivery(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	rcv := newReceiver(t, clk.Now, func(n int, _ delivery) int {
		if n == 1 {
			m.DeleteWebhook("wh_1")
		}
		return http.StatusOK
	})
	hookRow(m, "wh_1", rcv.URL)
	appendMerged(m, "/a")
	appendMerged(m, "/b")
	d := newDispatcher(t, m, clk, nil)
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(rcv.deliveries()); n != 1 {
		t.Fatalf("kept delivering to a deleted hook: %d requests", n)
	}
}

func TestBadSecretIsAFailedAttempt(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	rcv := newReceiver(t, clk.Now, nil)
	hookRow(m, "wh_1", rcv.URL)
	appendMerged(m, "/a")
	d := newDispatcher(t, m, clk, func(c *Config) {
		c.OpenSecret = func([]byte) ([]byte, error) { return nil, errors.New("wrong master key") }
	})
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	h, _ := m.Webhook("wh_1")
	if len(rcv.deliveries()) != 0 || h.State != HookRetrying || !strings.Contains(h.LastError, "open secret") {
		t.Fatalf("row = %+v", h)
	}
}

// TestRun exercises the real loop: Notify wakes it, and a failed attempt is
// retried by the backoff timer without another Notify or poll.
func TestRun(t *testing.T) {
	m := NewMemStore(nil)
	var fails atomic.Int32
	fails.Store(1)
	rcv := newReceiver(t, time.Now, func(_ int, d delivery) int {
		if d.id == 2 && fails.Add(-1) >= 0 {
			return http.StatusInternalServerError
		}
		return http.StatusOK
	})
	hookRow(m, "wh_1", rcv.URL)
	d, err := New(Config{
		Store: m, OpenSecret: identity, Access: allowAll{}, Holder: "test",
		AllowHTTP: true, AllowInternal: true,
		PollInterval: time.Hour, BackoffBase: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Run returned %v", err)
		}
	}()

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; deliveries %v", what, ids(rcv.deliveries()))
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	appendMerged(m, "/a")
	d.Notify(1)
	waitFor("event 1", func() bool { return len(rcv.deliveries()) == 1 })

	appendMerged(m, "/b")
	appendMerged(m, "/c")
	d.Notify(3)
	waitFor("events 2 and 3 after one retry", func() bool {
		h, _ := m.Webhook("wh_1")
		return h.Cursor == 3
	})
	if got, want := ids(rcv.deliveries()), []int64{1, 2, 2, 3}; !equalIDs(got, want) {
		t.Fatalf("delivered %v, want %v", got, want)
	}
	for _, g := range rcv.deliveries() {
		if g.sigErr != nil {
			t.Fatalf("signature: %v", g.sigErr)
		}
	}
}

// TestEventCommittedLateIsNotLost is the case from design 6.7: A takes
// event_id 2, B takes 3 and commits first. The store holds 3 back while 2 is
// open (the OutboxAfter contract), so the cursor never passes 2 and both are
// delivered, in order, once A commits.
func TestEventCommittedLateIsNotLost(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	m := NewMemStore(clk.Now)
	rcv := newReceiver(t, clk.Now, nil)
	hookRow(m, "wh_1", rcv.URL)
	d := newDispatcher(t, m, clk, nil)

	appendMerged(m, "/app/a.go") // 1
	a := m.Begin()               // 2, open
	appendMerged(m, "/app/b.go") // 3, committed first
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := ids(rcv.deliveries()); !equalIDs(got, []int64{1}) {
		t.Fatalf("delivered %v while 2 is open, want [1]", got)
	}
	if h, _ := m.Webhook("wh_1"); h.Cursor != 1 {
		t.Fatalf("cursor = %d while 2 is open, want 1", h.Cursor)
	}

	a.Commit(OutboxEvent{Type: core.EventDraftConflict, Paths: []string{"/app/a.go"}})
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := ids(rcv.deliveries()); !equalIDs(got, []int64{1, 2, 3}) {
		t.Fatalf("delivered %v, want [1 2 3]", got)
	}

	// A rolled-back id is a gap that never fills: delivery goes past it.
	b := m.Begin()               // 4
	appendMerged(m, "/app/c.go") // 5
	b.Rollback()
	if err := d.DeliverOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := ids(rcv.deliveries()); !equalIDs(got, []int64{1, 2, 3, 5}) {
		t.Fatalf("delivered %v, want [1 2 3 5]", got)
	}
}

func TestNewRequiresStoreSecretAndAccess(t *testing.T) {
	m := NewMemStore(nil)
	for name, cfg := range map[string]Config{
		"store":  {OpenSecret: identity, Access: allowAll{}},
		"secret": {Store: m, Access: allowAll{}},
		"access": {Store: m, OpenSecret: identity},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("New without %s: no error", name)
		}
	}
	if _, err := New(Config{Store: m, OpenSecret: identity, Access: allowAll{}}); err != nil {
		t.Fatalf("New with all three: %v", err)
	}
}
