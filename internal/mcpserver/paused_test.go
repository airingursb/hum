package mcpserver

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// pausedObject is humd's SESSION_PAUSED error object (9.8, issue #83).
const pausedObject = `{"code":"SESSION_PAUSED","message":"writes of this session are paused",` +
	`"next":["hum key resume k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1A  # run by the key owner"],` +
	`"details":{"key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1A","agent_session":"s1","paused_at":"2026-12-19T10:00:00Z","reason":"rate_limited"},` +
	`"request_id":"req_p","retryable":false}`

// TestSessionPaused: a write tool that gets SESSION_PAUSED sends the
// request once and hands humd's object, next included, to the agent as is.
func TestSessionPaused(t *testing.T) {
	srv, b := humd(t, map[string]string{"/hum/a.md": "a"})
	cs := connect(t, b)
	var d client.DraftOpened
	call(t, cs, "hum_draft_open", map[string]any{"title": "a", "paths": []string{"/hum/a.md"}}, &d)
	f := clienttest.Failure{Status: 429, Code: apierr.SessionPaused, RawBody: `{"error":` + pausedObject + `}`}
	for _, tc := range []struct {
		route, tool string
		args        map[string]any
	}{
		{"POST /drafts/" + d.DraftID + "/changes", "hum_write", map[string]any{"draft": d.DraftID, "path": "/hum/a.md", "content": "b"}},
		{"POST /drafts/" + d.DraftID + "/merge", "hum_submit", map[string]any{"draft": d.DraftID}},
		{"POST /drafts", "hum_draft_open", map[string]any{"title": "b", "paths": []string{"/hum/"}}},
	} {
		srv.Fail(tc.route, f, f)
		before := 0
		for _, r := range srv.Requests() {
			if r.Method+" "+r.Path == tc.route {
				before++
			}
		}
		e, raw := toolErr(t, cs, tc.tool, tc.args)
		if e.Code != apierr.SessionPaused || raw != pausedObject {
			t.Fatalf("%s: error = %s, want humd's object as sent", tc.tool, raw)
		}
		if len(e.Next) != 1 || !strings.HasPrefix(e.Next[0], "hum key resume ") || e.Retryable {
			t.Fatalf("%s: next/retryable = %v %v", tc.tool, e.Next, e.Retryable)
		}
		n := 0
		for _, r := range srv.Requests() {
			if r.Method+" "+r.Path == tc.route {
				n++
			}
		}
		if n-before != 1 {
			t.Fatalf("%s: sent %d times, want once", tc.tool, n-before)
		}
	}
}
