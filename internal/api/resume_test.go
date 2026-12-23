package api

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// POST /keys/{key_id}/resume (9.8, D47): the access layer checks issue and
// the Idempotency-Key, answers SESSION_PAUSED to a paused session before
// core runs, and otherwise hands the key to core.Keys.ResumeWrites.

// secretS3 is a session key of user:dave that may issue keys, so its
// resume calls get past x-hum-ops.
var secretS3 = "hum_" + strings.Repeat("M", 42) + "A"

func init() {
	callers[secretS3] = core.Caller{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0C5A", Principal: "user:dave", Kind: core.KeySession,
		AgentSession: "s3", Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpIssue}}
}

func resumePath(id string) string { return "/api/v1/keys/" + id + "/resume" }

// resumeFromCallers makes the fake core answer ResumeWrites with the key
// of callers that has the id, unpaused, or NOT_FOUND.
func resumeFromCallers(h *harness) {
	h.core.resumeWrites = func(_ core.Caller, id string) (core.KeyInfo, error) {
		for _, c := range callers {
			if c.KeyID == id {
				return core.KeyInfo{KeyID: c.KeyID, Kind: c.Kind, Principal: c.Principal, AgentSession: c.AgentSession,
					Paths: c.Paths, Ops: c.Ops, IssuedBy: "user:root", CreatedAt: t0}, nil
			}
		}
		return core.KeyInfo{}, &core.Error{Code: apierr.NotFound, Message: "no key " + id}
	}
}

func TestResumeKeyWrites(t *testing.T) {
	h := newHarness(t)
	resumeFromCallers(h)
	id := callers[secretS1].KeyID
	var gotID string
	inner := h.core.resumeWrites
	h.core.resumeWrites = func(c core.Caller, k string) (core.KeyInfo, error) {
		gotID = k
		if c.KeyID != callers[secretAdmin].KeyID {
			t.Errorf("caller %s", c.KeyID)
		}
		return inner(c, k)
	}

	r1 := h.do("POST", resumePath(id), secretAdmin, "resume-1", nil)
	if r1.status != 200 {
		t.Fatalf("resume: %d %s", r1.status, r1.body)
	}
	if gotID != id {
		t.Fatalf("core got key %q, want %q", gotID, id)
	}
	if idem := h.core.lastIdem("ResumeWrites"); idem == nil || idem.Key != "resume-1" || idem.Encode == nil {
		t.Fatalf("idempotency not passed to core: %+v", idem)
	}
	m := r1.json(t)
	spec := loadSpec(t)
	checkShape(t, spec, specSchema(t, spec, "Key"), jsonOf(t, m), "resume reply")
	if m["key_id"] != id || m["writes_paused_at"] != nil || m["writes_paused_reason"] != nil {
		t.Fatalf("reply %s", r1.body)
	}

	// The same Idempotency-Key replays the reply; core runs once.
	r2 := h.do("POST", resumePath(id), secretAdmin, "resume-1", nil)
	if r2.status != 200 || r2.header.Get("Idempotent-Replayed") != "true" || !bytes.Equal(r1.body, r2.body) {
		t.Fatalf("replay: %d %v %s", r2.status, r2.header, r2.body)
	}
	if n := h.core.count("ResumeWrites"); n != 1 {
		t.Fatalf("ResumeWrites calls %d, want 1", n)
	}
}

// TestResumeKeyWritesChecks: what the access layer rejects never reaches
// core; what core rejects comes back as core said.
func TestResumeKeyWritesChecks(t *testing.T) {
	h := newHarness(t)
	resumeFromCallers(h)
	id := callers[secretS1].KeyID
	h.do("POST", resumePath(id), "", "r0", nil).errObj(t, 401, apierr.Unauthenticated)
	h.do("POST", resumePath(id), secretExpired, "r1", nil).errObj(t, 401, apierr.KeyExpired)
	h.do("POST", resumePath(id), secretAdmin, "", nil).errObj(t, 400, apierr.IdemKeyRequired)
	// No issue op: 403 before core, whatever the key.
	e := h.do("POST", resumePath(id), secretWriter, "r2", nil).errObj(t, 403, apierr.OpForbidden)
	if d, _ := e["details"].(map[string]any); d["need"] != "issue" {
		t.Fatalf("details %v", e["details"])
	}
	if n := h.core.count("ResumeWrites"); n != 0 {
		t.Fatalf("ResumeWrites calls %d, want 0", n)
	}

	h.do("POST", resumePath("k_01JFR3ZB8W1V2Q6X7Y8Z9A0ZZZ"), secretAdmin, "r3", nil).errObj(t, 404, apierr.NotFound)
	h.core.resumeWrites = func(core.Caller, string) (core.KeyInfo, error) {
		return core.KeyInfo{}, &core.Error{Code: apierr.OpForbidden, Message: "a paused session cannot lift its own pause",
			Details: map[string]any{"need": "issue"}}
	}
	h.do("POST", resumePath(id), secretNoRead, "r4", nil).errObj(t, 403, apierr.OpForbidden)
	// A body is not part of the contract and is ignored.
	resumeFromCallers(h)
	if r := h.do("POST", resumePath(id), secretAdmin, "r5", `{"x":1}`); r.status != 200 {
		t.Fatalf("with a body: %d %s", r.status, r.body)
	}
}

// TestResumeKeyWritesPausedCaller: a paused session's resume call is a
// write like any other and answers SESSION_PAUSED before core runs and
// before the Idempotency-Key is reserved.
func TestResumeKeyWritesPausedCaller(t *testing.T) {
	pauser := NewMemPauser()
	cfg := DefaultRateLimit()
	cfg.Pauser = pauser
	h := rlHarness(t, cfg)
	resumeFromCallers(h)
	s3 := callers[secretS3]
	_ = pauser.PauseWrites(context.Background(), Pause{Subject: PauseSubject(s3), KeyID: s3.KeyID, Principal: s3.Principal,
		AgentSession: s3.AgentSession, Reason: "rate_limited", PausedAt: t0})

	e := h.do("POST", resumePath(s3.KeyID), secretS3, "self", nil).errObj(t, 429, apierr.SessionPaused)
	if d, _ := e["details"].(map[string]any); d["key_id"] != s3.KeyID || d["agent_session"] != "s3" {
		t.Fatalf("details %v", e["details"])
	}
	// Another session's pause cannot be lifted from a paused session either.
	h.do("POST", resumePath(callers[secretS1].KeyID), secretS3, "other", nil).errObj(t, 429, apierr.SessionPaused)
	if n := h.core.count("ResumeWrites"); n != 0 {
		t.Fatalf("ResumeWrites calls %d, want 0", n)
	}

	// An admin resumes it; the in-process pause goes with core's.
	if r := h.do("POST", resumePath(s3.KeyID), secretAdmin, "admin-1", nil); r.status != 200 {
		t.Fatalf("resume by an admin: %d %s", r.status, r.body)
	}
	if ps := pauser.Paused(); len(ps) != 0 {
		t.Fatalf("still paused: %+v", ps)
	}
	if r := postDraft(h, secretS3, "after"); r.status != 201 {
		t.Fatalf("write after resume: %d %s", r.status, r.body)
	}
	// SESSION_PAUSED was not stored under "self": the same key now runs.
	if r := h.do("POST", resumePath(s3.KeyID), secretS3, "self", nil); r.status != 200 || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("same key after resume: %d %v %s", r.status, r.header, r.body)
	}
}

// TestResumeKeyWritesAnyKeyOfSession: the pause is the session's, so the
// id of any of its keys lifts it, also one that did not tip it over.
func TestResumeKeyWritesAnyKeyOfSession(t *testing.T) {
	pauser := NewMemPauser()
	cfg := DefaultRateLimit()
	cfg.Pauser = pauser
	h := rlHarness(t, cfg)
	resumeFromCallers(h)
	s1 := callers[secretS1]
	_ = pauser.PauseWrites(context.Background(), Pause{Subject: PauseSubject(s1), KeyID: s1.KeyID, Principal: s1.Principal,
		AgentSession: s1.AgentSession, Reason: "rate_limited", PausedAt: t0})
	postDraft(h, secretS1b, "b0").errObj(t, 429, apierr.SessionPaused)

	r := h.do("POST", resumePath(callers[secretS1b].KeyID), secretAdmin, "r", nil)
	if r.status != 200 {
		t.Fatalf("resume: %d %s", r.status, r.body)
	}
	// One write of the person's bucket (Session × PersonFactor): the route
	// costs a write like DELETE /keys/{key_id}.
	checkRL(t, r, 300, 299, 1)
	if r := postDraft(h, secretS1, "a1"); r.status != 201 {
		t.Fatalf("write after resume: %d %s", r.status, r.body)
	}
	// A failed resume lifts nothing.
	_ = pauser.PauseWrites(context.Background(), Pause{Subject: PauseSubject(s1), KeyID: s1.KeyID, Reason: "rate_limited", PausedAt: t0})
	h.core.resumeWrites = func(core.Caller, string) (core.KeyInfo, error) {
		return core.KeyInfo{}, &core.Error{Code: apierr.Unavailable, Message: "down"}
	}
	h.do("POST", resumePath(s1.KeyID), secretAdmin, "r2", nil).errObj(t, 503, apierr.Unavailable)
	if len(pauser.Paused()) != 1 {
		t.Fatal("a failed resume lifted the pause")
	}
}
