package main

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// TestSessionPausedExits7: a paused session's write is not retried and
// exits 7 (wait for a person) with humd's next on stdout.
func TestSessionPausedExits7(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	body := `{"error":{"code":"SESSION_PAUSED","message":"writes of this session are paused",` +
		`"next":["hum key resume k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1A  # run by the key owner"],` +
		`"details":{"key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1A","agent_session":"s1","paused_at":"2026-12-19T10:00:00Z","reason":"rate_limited"},` +
		`"retryable":false}}`
	f := clienttest.Failure{Status: 429, Code: apierr.SessionPaused, RawBody: body}
	srv.Fail("POST /drafts", f, f, f, f)
	r := run(t, srv, nil, "", "draft", "new", "t", "--paths", "/hum/")
	if r.code != apierr.ExitWaitHuman || r.errCode(t) != "SESSION_PAUSED" || len(srv.Requests()) != 1 {
		t.Fatalf("exit %d, %d requests: %s", r.code, len(srv.Requests()), r.stdout)
	}
	if !strings.Contains(r.stdout, "hum key resume k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1A") {
		t.Fatalf("next not shown: %s", r.stdout)
	}
}
