package api

import (
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
)

// expires_in is capped at MaxKeyExpiresIn so the seconds-to-Duration
// conversion cannot overflow into a short or negative TTL (issue #150).
func TestIssueKeyExpiresInCap(t *testing.T) {
	h := newHarness(t)
	body := func(sec int64) map[string]any {
		return map[string]any{"kind": "session", "paths": []string{"/hum/docs/"}, "ops": []string{"read"},
			"expires_in": sec, "agent_session": "s_1"}
	}

	// Exactly the cap: accepted, and the expiry is 36500 days out.
	r := h.do("POST", "/api/v1/keys", secretAdmin, "cap", body(MaxKeyExpiresIn))
	m := r.json(t)
	want := t0.Add(36500 * 24 * time.Hour).Format(time.RFC3339)
	if key, _ := m["key"].(map[string]any); r.status != 201 || key["expires_at"] != want {
		t.Fatalf("at cap: %d %s, want expires_at %s", r.status, r.body, want)
	}
	if n := h.core.count("IssueKey"); n != 1 {
		t.Fatalf("IssueKey calls %d, want 1", n)
	}

	// One past the cap, and values whose Duration would overflow
	// (MaxInt64 seconds wraps to -1s; MaxInt64/1e9+1 seconds wraps
	// negative), are rejected before core sees them.
	over := []int64{MaxKeyExpiresIn + 1, math.MaxInt64 / int64(time.Second), math.MaxInt64/int64(time.Second) + 1, math.MaxInt64}
	for i, sec := range over {
		h.do("POST", "/api/v1/keys", secretAdmin, "over-"+strconv.Itoa(i), body(sec)).errObj(t, 400, apierr.InvalidArgument)
	}
	if n := h.core.count("IssueKey"); n != 1 {
		t.Fatalf("over-cap requests reached core: IssueKey calls %d", n)
	}

	// The lower bound is unchanged: 60 passes; 59, 0 and negatives fail.
	if r := h.do("POST", "/api/v1/keys", secretAdmin, "min", body(MinKeyExpiresIn)); r.status != 201 {
		t.Fatalf("at minimum: %d %s", r.status, r.body)
	}
	for i, sec := range []int64{MinKeyExpiresIn - 1, 0, -1, math.MinInt64} {
		h.do("POST", "/api/v1/keys", secretAdmin, "under-"+strconv.Itoa(i), body(sec)).errObj(t, 400, apierr.InvalidArgument)
	}
	if n := h.core.count("IssueKey"); n != 2 {
		t.Fatalf("IssueKey calls %d, want 2", n)
	}
}
