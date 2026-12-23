package main

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func newSessionKey(t *testing.T, srv *clienttest.Server, session string) string {
	t.Helper()
	r := run(t, srv, nil, "", "key", "create", "--paths", "/hum/", "--session", session, "--ttl", "1h", "--ops", "read,write")
	if r.code != 0 {
		t.Fatalf("create: exit %d: %s", r.code, r.stdout)
	}
	return r.out(t)["key"].(map[string]any)["key_id"].(string)
}

// TestKeyResume: hum key resume posts to /keys/{id}/resume with an
// Idempotency-Key and prints the key; -H says the session can write.
func TestKeyResume(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	a := newSessionKey(t, srv, "s1")
	b := newSessionKey(t, srv, "s1")
	srv.PauseKey(a, "2026-12-19T10:00:00Z", "rate_limited")

	// show: JSON is the server's body, -H adds a paused line.
	r := run(t, srv, nil, "", "key", "show", b)
	if r.code != 0 || r.out(t)["writes_paused_at"] != "2026-12-19T10:00:00Z" || r.out(t)["writes_paused_reason"] != "rate_limited" {
		t.Fatalf("show: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "key", "show", b, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "paused:    2026-12-19T10:00:00Z (rate_limited); writes stop until hum key resume "+b) {
		t.Fatalf("show -H: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "key", "resume", b, "--idempotency-key", "res-1")
	if r.code != 0 || r.out(t)["key_id"] != b || r.out(t)["writes_paused_at"] != nil {
		t.Fatalf("resume: exit %d: %s", r.code, r.stdout)
	}
	req := srv.Requests()[len(srv.Requests())-1]
	if req.Method != "POST" || req.Path != "/keys/"+b+"/resume" || req.IdempotencyKey != "res-1" {
		t.Fatalf("request %+v", req)
	}
	// The pause was the session's: the first key is free too.
	if r := run(t, srv, nil, "", "key", "show", a); r.out(t)["writes_paused_at"] != nil {
		t.Fatalf("first key still paused: %s", r.stdout)
	}
	r = run(t, srv, nil, "", "key", "resume", a, "-H")
	if r.code != 0 || r.stdout != "writes of session s1 ("+a+") are not paused\n" {
		t.Fatalf("resume -H: exit %d: %q", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "key", "resume", "k_01JFR4XXXXXXXXXXXXXXXXXXXX")
	if r.code != apierr.ExitNotFound || r.errCode(t) != "NOT_FOUND" {
		t.Fatalf("missing: exit %d: %s", r.code, r.stdout)
	}
	// The fake's own key may not lift its own pause.
	r = run(t, srv, nil, "", "key", "resume", "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C")
	if r.code == 0 || r.errCode(t) != "OP_FORBIDDEN" {
		t.Fatalf("self: exit %d: %s", r.code, r.stdout)
	}
	n := len(srv.Requests())
	for _, args := range [][]string{{"key", "resume"}, {"key", "resume", a, b}} {
		if r := run(t, srv, nil, "", args...); r.code != apierr.ExitUsage {
			t.Fatalf("%v: exit %d: %s", args, r.code, r.stdout)
		}
	}
	if len(srv.Requests()) != n {
		t.Fatal("a usage error reached the server")
	}
}

// TestKeyResumePaused: a paused session's own hum key resume exits 7
// with humd's next, not retried.
func TestKeyResumePaused(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	id := "k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1A"
	body := `{"error":{"code":"SESSION_PAUSED","message":"writes of this session are paused",` +
		`"next":["hum key resume ` + id + `  # run by the key owner"],` +
		`"details":{"key_id":"` + id + `","agent_session":"s1","paused_at":"2026-12-19T10:00:00Z","reason":"rate_limited"},` +
		`"retryable":false}}`
	srv.Fail("POST /keys/"+id+"/resume", clienttest.Failure{Status: 429, Code: apierr.SessionPaused, RawBody: body})
	r := run(t, srv, nil, "", "key", "resume", id)
	if r.code != apierr.ExitWaitHuman || r.errCode(t) != "SESSION_PAUSED" || len(srv.Requests()) != 1 {
		t.Fatalf("exit %d, %d requests: %s", r.code, len(srv.Requests()), r.stdout)
	}
}

// TestKeyListPaused: the PAUSED column in -H, and --paused filters on the
// client over every page, printing one page without next_cursor.
func TestKeyListPaused(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	a := newSessionKey(t, srv, "s1")
	b := newSessionKey(t, srv, "s2")
	c := newSessionKey(t, srv, "s1")
	srv.PauseKey(a, "2026-12-19T10:00:00Z", "rate_limited")

	r := run(t, srv, nil, "", "key", "list", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "PAUSED") {
		t.Fatalf("list -H: exit %d: %s", r.code, r.stdout)
	}
	for _, line := range strings.Split(r.stdout, "\n") {
		paused := strings.Contains(line, "2026-12-19T10:00:00Z")
		if (strings.Contains(line, a) || strings.Contains(line, c)) != paused {
			t.Fatalf("PAUSED column wrong in %q:\n%s", line, r.stdout)
		}
	}

	r = run(t, srv, nil, "", "key", "list", "--paused")
	if r.code != 0 {
		t.Fatalf("--paused: exit %d: %s", r.code, r.stdout)
	}
	m := r.out(t)
	keys, _ := m["keys"].([]any)
	if len(keys) != 2 || m["next_cursor"] != nil {
		t.Fatalf("--paused: %s", r.stdout)
	}
	for i, want := range []string{a, c} {
		k := keys[i].(map[string]any)
		if k["key_id"] != want || k["writes_paused_reason"] != "rate_limited" || k["agent_session"] != "s1" {
			t.Fatalf("--paused key %d: %v", i, k)
		}
	}
	if strings.Contains(r.stdout, b) {
		t.Fatalf("unpaused key listed: %s", r.stdout)
	}

	srv.Fail("GET /keys", clienttest.Failure{Status: 403, Code: apierr.OpForbidden})
	if r := run(t, srv, nil, "", "key", "list", "--paused"); r.code == 0 || r.errCode(t) != "OP_FORBIDDEN" {
		t.Fatalf("error: exit %d: %s", r.code, r.stdout)
	}
}

// TestKeyListPausedPages: --paused follows next_cursor from --cursor on
// and stops at a cursor it has already seen.
func TestKeyListPausedPages(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	key := func(id, paused string) string {
		at, reason := "null", "null"
		if paused != "" {
			at, reason = `"`+paused+`"`, `"rate_limited"`
		}
		return `{"key_id":"` + id + `","kind":"session","principal":"user:tester","paths":["/hum/"],"ops":["read"],` +
			`"writes_paused_at":` + at + `,"writes_paused_reason":` + reason + `,"created_at":"2026-12-18T00:00:00Z"}`
	}
	page := func(next string, keys ...string) clienttest.Failure {
		n := "null"
		if next != "" {
			n = `"` + next + `"`
		}
		return clienttest.Failure{Status: 200, RawBody: `{"keys":[` + strings.Join(keys, ",") + `],"next_cursor":` + n + `}`}
	}
	srv.Fail("GET /keys",
		page("c2", key("k_01JFR4A0000000000000000001", "2026-12-19T10:00:00Z"), key("k_01JFR4A0000000000000000002", "")),
		page("c3", key("k_01JFR4A0000000000000000003", "")),
		page("c2", key("k_01JFR4A0000000000000000004", "2026-12-19T11:00:00Z")),
	)
	r := run(t, srv, nil, "", "key", "list", "--paused", "--cursor", "c1", "--limit", "2")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	keys, _ := r.out(t)["keys"].([]any)
	if len(keys) != 2 || keys[0].(map[string]any)["key_id"] != "k_01JFR4A0000000000000000001" ||
		keys[1].(map[string]any)["key_id"] != "k_01JFR4A0000000000000000004" {
		t.Fatalf("keys: %s", r.stdout)
	}
	reqs := srv.Requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests, want 3 (stop at the repeated cursor)", len(reqs))
	}
	for i, want := range []string{"cursor=c1", "cursor=c2", "cursor=c3"} {
		if !strings.Contains(reqs[i].Query, want) || !strings.Contains(reqs[i].Query, "limit=2") {
			t.Fatalf("request %d query %q, want %s", i, reqs[i].Query, want)
		}
	}
}
