package api

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// pauseCore is the fake core with the write pause of D47: PauseWrites
// keeps a row per core.WritePauseSubject, Authenticate fills
// Caller.WritesPausedAt from it, ResumeWrites lifts it.
type pauseCore struct {
	*fakeCore
	mu     sync.Mutex
	rows   map[string]core.PauseWritesRequest
	at     map[string]time.Time
	now    func() time.Time
	pauses []core.PauseWritesRequest
	fail   error
}

func newPauseCore(now func() time.Time) *pauseCore {
	return &pauseCore{fakeCore: newFakeCore(), rows: map[string]core.PauseWritesRequest{}, at: map[string]time.Time{}, now: now}
}

func callerByKey(id string) (core.Caller, bool) {
	for _, c := range callers {
		if c.KeyID == id {
			return c, true
		}
	}
	return core.Caller{}, false
}

func subjectOf(c core.Caller) string {
	return core.WritePauseSubject(c.Kind, c.KeyID, c.Principal, c.AgentSession)
}

func (p *pauseCore) PauseWrites(_ context.Context, req core.PauseWritesRequest) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pauses = append(p.pauses, req)
	if p.fail != nil {
		return p.fail
	}
	c, ok := callerByKey(req.KeyID)
	if !ok {
		return &core.Error{Code: apierr.NotFound, Message: "no key " + req.KeyID}
	}
	s := subjectOf(c)
	if _, ok := p.rows[s]; !ok {
		p.rows[s], p.at[s] = req, p.now()
	}
	return nil
}

func (p *pauseCore) Authenticate(ctx context.Context, secret string) (core.Caller, error) {
	c, err := p.fakeCore.Authenticate(ctx, secret)
	if err != nil {
		return c, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if row, ok := p.rows[subjectOf(c)]; ok {
		at := p.at[subjectOf(c)]
		c.WritesPausedAt, c.WritesPausedReason, c.WritesPausedKeyID = &at, row.Reason, row.KeyID
	}
	return c, nil
}

func (p *pauseCore) ResumeWrites(_ context.Context, _ core.Caller, id string, _ *core.Idempotency) (core.KeyInfo, error) {
	c, ok := callerByKey(id)
	if !ok {
		return core.KeyInfo{}, &core.Error{Code: apierr.NotFound, Message: "no key " + id}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.rows, subjectOf(c))
	return core.KeyInfo{KeyID: c.KeyID, Kind: c.Kind, Principal: c.Principal, AgentSession: c.AgentSession, CreatedAt: t0}, nil
}

func corePauseHarness(t *testing.T) (*harness, *pauseCore) {
	h := newHarness(t)
	clock := func() time.Time { h.nowMu.Lock(); defer h.nowMu.Unlock(); return h.now }
	pc := newPauseCore(clock)
	h.core = pc.fakeCore
	openDraftOK(h)
	cfg := DefaultRateLimit()
	cfg.Session.WritePerMin = 1
	cfg.PauseAfter = 2
	cfg.Pauser = NewCorePauser(pc)
	h.srv = New(Config{Core: pc, Idem: h.idem, Version: "0.1.0-test", Now: clock, Logger: quiet, RateLimit: cfg})
	return h, pc
}

// TestCorePauser: the core-backed Pauser pauses through
// core.Keys.PauseWrites and reads the pause from the Caller, so a pause
// core keeps stops every key of the session until ResumeWrites lifts it.
func TestCorePauser(t *testing.T) {
	h, pc := corePauseHarness(t)
	s1, s1b := callers[secretS1], callers[secretS1b]

	if r := postDraft(h, secretS1, "ok"); r.status != 201 {
		t.Fatal(r.status, string(r.body))
	}
	postDraft(h, secretS1, "x1").errObj(t, 429, apierr.RateLimited)
	if len(pc.pauses) != 0 {
		t.Fatalf("paused after one limit: %+v", pc.pauses)
	}
	postDraft(h, secretS1, "x2").errObj(t, 429, apierr.RateLimited)
	want := core.PauseWritesRequest{KeyID: s1.KeyID, Reason: "rate_limited", Class: "write", Count: 2}
	if len(pc.pauses) != 1 || pc.pauses[0] != want {
		t.Fatalf("PauseWrites calls %+v, want [%+v]", pc.pauses, want)
	}

	h.advance(time.Minute) // tokens back; core keeps the pause
	for _, secret := range []string{secretS1, secretS1b} {
		e := postDraft(h, secret, "paused").errObj(t, 429, apierr.SessionPaused)
		d, _ := e["details"].(map[string]any)
		// Both keys of the session get the key that tipped the pause
		// (Caller.WritesPausedKeyID, D47), not their own.
		if d["key_id"] != s1.KeyID || d["agent_session"] != "s1" || d["reason"] != "rate_limited" ||
			d["paused_at"] != "2026-12-19T10:00:00Z" {
			t.Fatalf("details = %v", d)
		}
		next, _ := e["next"].([]any)
		if len(next) != 1 || next[0] != "hum key resume "+s1.KeyID+"  # run by the key owner" {
			t.Fatalf("next = %v", next)
		}
	}
	if r := h.do("GET", "/api/v1/refs", secretS1, "", nil); r.status != 200 {
		t.Fatalf("read while paused: %d %s", r.status, r.body)
	}
	if r := postDraft(h, secretS2, "s2"); r.status != 201 {
		t.Fatalf("other session: %d %s", r.status, r.body)
	}

	// The id of the second key lifts the session's pause.
	if r := h.do("POST", resumePath(s1b.KeyID), secretAdmin, "resume", nil); r.status != 200 {
		t.Fatalf("resume: %d %s", r.status, r.body)
	}
	if r := postDraft(h, secretS1, "paused"); r.status != 201 {
		t.Fatalf("write after resume: %d %s", r.status, r.body)
	}
}

// TestCorePauserFailOpen: when core cannot record the pause the request
// still answers RATE_LIMITED and later writes are only limited.
func TestCorePauserFailOpen(t *testing.T) {
	h, pc := corePauseHarness(t)
	pc.fail = &core.Error{Code: apierr.Unavailable, Message: "down"}
	postDraft(h, secretS1, "ok")
	postDraft(h, secretS1, "x1").errObj(t, 429, apierr.RateLimited)
	postDraft(h, secretS1, "x2").errObj(t, 429, apierr.RateLimited)
	if len(pc.pauses) != 1 {
		t.Fatalf("PauseWrites calls %d", len(pc.pauses))
	}
	h.advance(time.Minute)
	if r := postDraft(h, secretS1, "y"); r.status != 201 {
		t.Fatalf("not paused: %d %s", r.status, r.body)
	}
}

func TestCorePauserWritesPaused(t *testing.T) {
	p := NewCorePauser(nil)
	c := callers[secretNoSess]
	if got, err := p.WritesPaused(context.Background(), c); got != nil || err != nil {
		t.Fatalf("not paused: %+v %v", got, err)
	}
	c.WritesPausedAt, c.WritesPausedReason, c.WritesPausedKeyID = &t0, "rate_limited", "k_01JFR3ZB8W1V2Q6X7Y8Z9A0C9Z"
	got, err := p.WritesPaused(context.Background(), c)
	want := Pause{Subject: Subject{SubjectKey, c.KeyID}, KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0C9Z", Principal: c.Principal,
		Reason: "rate_limited", PausedAt: t0}
	if err != nil || got == nil || *got != want {
		t.Fatalf("paused: %+v %v, want %+v", got, err, want)
	}
}
