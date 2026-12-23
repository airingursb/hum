package client_test

import (
	"context"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func issueSessionKey(t *testing.T, c *client.Client, session, idem string) string {
	t.Helper()
	k, err := c.IssueKey(context.Background(), client.IssueKeyRequest{Kind: "session", Paths: []string{"/hum/"},
		Ops: []string{"read", "write"}, ExpiresIn: 3600, AgentSession: session}, idem)
	if err != nil {
		t.Fatal(err)
	}
	return k.Key.KeyID
}

// TestResumeKey: POST /keys/{id}/resume with an Idempotency-Key and no
// body; the pause fields of Key decode, and the pause is the session's.
func TestResumeKey(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()
	a := issueSessionKey(t, c, "s1", "i1")
	b := issueSessionKey(t, c, "s1", "i2")
	other := issueSessionKey(t, c, "s2", "i3")
	if !srv.PauseKey(a, "2026-12-19T10:00:00Z", "rate_limited") {
		t.Fatal("PauseKey found no key")
	}

	for _, id := range []string{a, b} {
		k, err := c.GetKey(ctx, id)
		if err != nil || !k.Paused() || *k.WritesPausedAt != "2026-12-19T10:00:00Z" || *k.WritesPausedReason != "rate_limited" {
			t.Fatalf("%s: %+v %v", id, k, err)
		}
	}
	if k, err := c.GetKey(ctx, other); err != nil || k.Paused() || k.WritesPausedReason != nil {
		t.Fatalf("other session: %+v %v", k, err)
	}

	// The second key of the session lifts the pause of both.
	k, err := c.ResumeKey(ctx, b, "resume-1")
	if err != nil || k.KeyID != b || k.Paused() || len(k.Raw) == 0 {
		t.Fatalf("resume: %+v %v", k, err)
	}
	req := srv.Requests()[len(srv.Requests())-1]
	if req.Method != "POST" || req.Path != "/keys/"+b+"/resume" || req.IdempotencyKey != "resume-1" || req.Body != "" {
		t.Fatalf("request %+v", req)
	}
	if k, _ := c.GetKey(ctx, a); k.Paused() {
		t.Fatal("first key still paused")
	}
	// Not paused any more: 200, unchanged.
	if k, err := c.ResumeKey(ctx, a, ""); err != nil || k.Paused() {
		t.Fatalf("resume again: %+v %v", k, err)
	}
	if req := srv.Requests()[len(srv.Requests())-1]; req.IdempotencyKey == "" {
		t.Fatal("no Idempotency-Key generated")
	}

	_, err = c.ResumeKey(ctx, "k_01JFR4XXXXXXXXXXXXXXXXXXXX", "")
	if e, ok := client.AsError(err); !ok || e.Code != apierr.NotFound {
		t.Fatalf("unknown key: %v", err)
	}
}

// TestResumeKeyPaused: a paused session's own resume call answers
// SESSION_PAUSED, which is not retried.
func TestResumeKeyPaused(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, waits := newClient(t, srv)
	id := "k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1A"
	srv.Fail("POST /keys/"+id+"/resume", clienttest.Failure{Status: 429, Code: apierr.SessionPaused, RawBody: pausedBody})
	_, err := c.ResumeKey(context.Background(), id, "r")
	e, ok := client.AsError(err)
	if !ok || e.Code != apierr.SessionPaused || e.Attempts != 1 || len(*waits) != 0 {
		t.Fatalf("unexpected: %+v (waits %v)", err, *waits)
	}
}
