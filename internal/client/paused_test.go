package client_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// pausedBody is humd's SESSION_PAUSED object (9.8, issue #83).
const pausedBody = `{"error":{"code":"SESSION_PAUSED","message":"writes of this session are paused",` +
	`"next":["hum key resume k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1A  # run by the key owner"],` +
	`"details":{"key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1A","agent_session":"s1","paused_at":"2026-12-19T10:00:00Z","reason":"rate_limited"},` +
	`"request_id":"req_p","retryable":false}}`

// TestNoRetryOnSessionPaused: a paused session waits for a person, so the
// write is not sent again and next and details come back as sent.
func TestNoRetryOnSessionPaused(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, waits := newClient(t, srv)
	srv.Fail("POST /drafts", clienttest.Failure{Status: 429, Code: apierr.SessionPaused, RawBody: pausedBody})

	_, err := c.OpenDraft(context.Background(), client.OpenDraftRequest{Title: "t", Paths: []string{"/hum/"}}, "k1")
	e, ok := client.AsError(err)
	if !ok || e.Code != apierr.SessionPaused || e.ExitCode() != apierr.ExitWaitHuman || e.Retryable || e.Attempts != 1 {
		t.Fatalf("unexpected error: %+v", err)
	}
	if n := len(srv.Requests()); n != 1 || len(*waits) != 0 {
		t.Fatalf("SESSION_PAUSED was retried: %d requests, waits %v", n, *waits)
	}
	if len(e.Next) != 1 || e.Next[0] != "hum key resume k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1A  # run by the key owner" {
		t.Fatalf("next = %v", e.Next)
	}
	var d map[string]string
	if err := json.Unmarshal(e.Details, &d); err != nil || d["agent_session"] != "s1" || d["reason"] != "rate_limited" {
		t.Fatalf("details = %s (%v)", e.Details, err)
	}
}
