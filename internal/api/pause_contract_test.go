package api

import (
	"reflect"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Contract of the write pause (#83, D47): the SESSION_PAUSED details the
// access layer sends match SessionPausedDetails, the Key wire type carries
// the two pause fields of the openapi Key, the subject string core keeps a
// pause under is the access layer's pause subject, and the resume route
// answers 503 until it is wired.

func TestSessionPausedDetailsMatchOpenAPI(t *testing.T) {
	spec := loadSpec(t)
	schema := specSchema(t, spec, "SessionPausedDetails")
	for _, c := range []struct {
		name string
		c    core.Caller
		p    Pause
	}{
		{"session", core.Caller{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B3E", Kind: core.KeySession, AgentSession: "s_1"},
			Pause{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B3E", AgentSession: "s_1", Reason: "rate_limited", PausedAt: t0}},
		// A session key without a session: the pause is the key's own and
		// agent_session is "".
		{"no session", core.Caller{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B3E", Kind: core.KeySession},
			Pause{Reason: "rate_limited", PausedAt: t0}},
	} {
		ce := toCoreError(pausedError(c.c, &c.p))
		if ce.Code != apierr.SessionPaused {
			t.Fatalf("%s: code %s", c.name, ce.Code)
		}
		got := jsonOf(t, renderDetails(ce.Details)).(map[string]any)
		if keys := sortedKeys(got); !reflect.DeepEqual(keys, []string{"agent_session", "key_id", "paused_at", "reason"}) {
			t.Errorf("%s: keys %v", c.name, keys)
		}
		checkShape(t, spec, schema, got, c.name)
		if got["key_id"] != c.c.KeyID || got["paused_at"] != "2026-12-19T10:00:00Z" {
			t.Errorf("%s: details %v", c.name, got)
		}
	}
}

func TestKeyPauseFieldsMatchOpenAPI(t *testing.T) {
	spec := loadSpec(t)
	schema := specSchema(t, spec, "Key")
	for _, k := range []core.KeyInfo{
		{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B3E", Kind: core.KeySession, Principal: "user:carol", CreatedAt: t0},
		{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B3E", Kind: core.KeySession, Principal: "user:carol", CreatedAt: t0,
			WritesPausedAt: &t0, WritesPausedReason: "rate_limited"},
	} {
		got := jsonOf(t, toKey(k)).(map[string]any)
		checkShape(t, spec, schema, got, "Key")
		at, okAt := got["writes_paused_at"]
		reason, okReason := got["writes_paused_reason"]
		if !okAt || !okReason {
			t.Fatalf("pause fields must always be sent (null when not paused): %v", got)
		}
		if k.WritesPausedAt == nil && (at != nil || reason != nil) {
			t.Errorf("not paused: %v %v", at, reason)
		}
		if k.WritesPausedAt != nil && (at != "2026-12-19T10:00:00Z" || reason != "rate_limited") {
			t.Errorf("paused: %v %v", at, reason)
		}
	}
}

func TestWritePauseSubjectMatchesAccessLayer(t *testing.T) {
	for _, c := range []core.Caller{
		{KeyID: "k_1", Principal: "user:carol", Kind: core.KeySession, AgentSession: "s_1"},
		{KeyID: "k_2", Principal: "user:carol", Kind: core.KeySession},
		{KeyID: "k_3", Principal: "user:alice", Kind: core.KeyPerson, AgentSession: "s_9"},
		{KeyID: "k_4", Principal: "app:sync", Kind: core.KeyService},
	} {
		got := core.WritePauseSubject(c.Kind, c.KeyID, c.Principal, c.AgentSession)
		if want := PauseSubject(c).String(); got != want {
			t.Errorf("%+v: core subject %q, access layer %q", c, got, want)
		}
	}
}

// Placeholder until the access layer wires ResumeWrites: the route checks
// issue, answers 503 and never reaches core.
func TestResumeKeyWritesUnavailable(t *testing.T) {
	h := newHarness(t)
	path := "/api/v1/keys/k_01JFR3ZB8W1V2Q6X7Y8Z9A0B3E/resume"
	h.do("POST", path, secretAdmin, "r1", nil).errObj(t, 503, apierr.Unavailable)
	h.do("POST", path, secretWriter, "r2", nil).errObj(t, 403, apierr.OpForbidden)
	h.do("POST", path, secretAdmin, "", nil).errObj(t, 400, apierr.IdemKeyRequired)
	if n := h.core.count("ResumeWrites"); n != 0 {
		t.Fatalf("ResumeWrites calls %d, want 0", n)
	}
}
