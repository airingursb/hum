package main

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestKeyCreateDefaultsAndCanMerge(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()

	r := run(t, srv, nil, "", "key", "create", "--paths", "/hum/docs/", "--ttl", "12h")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	m := r.out(t)
	if !strings.HasPrefix(m["secret"].(string), "hum_") {
		t.Fatalf("no secret: %s", r.stdout)
	}
	body := srv.Requests()[len(srv.Requests())-1].Body
	for _, want := range []string{`"kind":"person"`, `"ops":["read","write","merge"]`, `"expires_in":43200`, `"paths":["/hum/docs/"]`} {
		if !strings.Contains(body, want) {
			t.Fatalf("body %s lacks %s", body, want)
		}
	}

	// acceptance 2's spelling: --can-merge=false is --ops read,write (D6)
	r = run(t, srv, nil, "", "key", "create", "--paths", "/hum/docs/", "--can-merge=false")
	if r.code != 0 || r.out(t)["key"].(map[string]any)["can_merge"] != false {
		t.Fatalf("can-merge=false: exit %d: %s", r.code, r.stdout)
	}
	if body := srv.Requests()[len(srv.Requests())-1].Body; !strings.Contains(body, `"ops":["read","write"]`) {
		t.Fatalf("body %s", body)
	}

	r = run(t, srv, nil, "", "key", "create", "--paths", "/hum/", "--session", "s-1", "--ttl", "1d", "--ops", "read,write")
	if r.code != 0 {
		t.Fatalf("session: exit %d: %s", r.code, r.stdout)
	}
	if body := srv.Requests()[len(srv.Requests())-1].Body; !strings.Contains(body, `"kind":"session"`) ||
		!strings.Contains(body, `"expires_in":86400`) || !strings.Contains(body, `"agent_session":"s-1"`) {
		t.Fatalf("session body %s", body)
	}
}

func TestKeyCreateOut(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "docs.key")

	r := run(t, srv, nil, "", "key", "create", "--paths", "/hum/docs/", "--out", out)
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	m := r.out(t)
	if _, has := m["secret"]; has || m["secret_file"] != out || strings.Contains(r.stdout, "hum_0") {
		t.Fatalf("secret leaked or file missing from output: %s", r.stdout)
	}
	data, err := os.ReadFile(out)
	if err != nil || !strings.HasPrefix(string(data), "hum_") {
		t.Fatalf("key file: %v %q", err, data)
	}
	if st, _ := os.Stat(out); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}

	n := len(srv.Requests())
	r = run(t, srv, nil, "", "key", "create", "--paths", "/hum/docs/", "--out", out)
	if r.code != apierr.ExitUsage || len(srv.Requests()) != n {
		t.Fatalf("existing --out: exit %d, %d requests: %s", r.code, len(srv.Requests())-n, r.stdout)
	}
}

func TestKeyCreateUsage(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	for _, args := range [][]string{
		{"key", "create"},
		{"key", "create", "--paths", "docs/"},
		{"key", "create", "--paths", "/hum/", "--ops", "read", "--can-merge=false"},
		{"key", "create", "--paths", "/hum/", "--ttl", "10s"},
		{"key", "create", "--paths", "/hum/", "--ttl", "soon"},
		{"key", "create", "--paths", "/hum/", "--kind", "session"},
	} {
		r := run(t, srv, nil, "", args...)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
			t.Fatalf("%v: exit %d: %s", args, r.code, r.stdout)
		}
	}
	if len(srv.Requests()) != 0 {
		t.Fatalf("usage errors reached the server: %+v", srv.Requests())
	}
	r := run(t, srv, nil, "", "key", "create", "--paths", "/elsewhere/")
	if r.code != apierr.ExitAuth || r.errCode(t) != "PATH_FORBIDDEN" {
		t.Fatalf("forbidden: exit %d: %s", r.code, r.stdout)
	}
}

// --ttl is capped at 36500 days, the server's expires_in cap, so a large
// day count cannot overflow time.Duration into a short TTL (issue #150).
func TestKeyCreateTTLCap(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()

	// Exactly the cap, in days and in hours: sent as 3153600000 seconds.
	for _, ttl := range []string{"36500d", "876000h"} {
		r := run(t, srv, nil, "", "key", "create", "--paths", "/hum/docs/", "--ttl", ttl)
		if r.code != 0 {
			t.Fatalf("--ttl %s: exit %d: %s", ttl, r.code, r.stdout)
		}
		if body := srv.Requests()[len(srv.Requests())-1].Body; !strings.Contains(body, `"expires_in":3153600000`) {
			t.Fatalf("--ttl %s: body %s", ttl, body)
		}
	}

	// One past the cap, the first day count that overflowed before
	// (106752d), and MaxInt64 days: usage errors, nothing sent.
	n := len(srv.Requests())
	for _, ttl := range []string{"36501d", "876001h", "106752d", strconv.Itoa(math.MaxInt64) + "d", "2562047h"} {
		r := run(t, srv, nil, "", "key", "create", "--paths", "/hum/docs/", "--ttl", ttl)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
			t.Fatalf("--ttl %s: exit %d: %s", ttl, r.code, r.stdout)
		}
	}
	if len(srv.Requests()) != n {
		t.Fatalf("over-cap --ttl reached the server: %+v", srv.Requests()[n:])
	}
}

func TestParseTTLNoOverflow(t *testing.T) {
	if d, err := parseTTL("36500d"); err != nil || d != 36500*24*time.Hour {
		t.Fatalf("36500d: %v %v", d, err)
	}
	for _, s := range []string{"36501d", "106752d", strconv.Itoa(math.MaxInt64) + "d"} {
		if d, err := parseTTL(s); err == nil {
			t.Fatalf("%s: got %v, want an error", s, d)
		}
	}
}

// A key issued for someone else needs --principal and the author flags, or
// that person's merges are audited and exported as the issuer (issue #22).
func TestKeyCreateForSomeoneElse(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()

	r := run(t, srv, nil, "", "help")
	if r.code != 0 {
		t.Fatalf("help: exit %d", r.code)
	}
	var line string
	for _, l := range strings.Split(r.stdout, "\n") {
		if strings.Contains(l, "[--principal user:<name>|app:<name>]") {
			line = l
		}
	}
	for _, f := range []string{"--principal", "--author-name", "--author-email"} {
		if !strings.Contains(line, f) {
			t.Fatalf("key create usage lacks %s:\n%s", f, r.stdout)
		}
		if !strings.Contains(r.stdout, "      "+f+" ") {
			t.Fatalf("usage does not say what %s does:\n%s", f, r.stdout)
		}
	}

	r = run(t, srv, nil, "", "key", "create", "--paths", "/hum/docs/", "--principal", "user:bob",
		"--author-name", "Bob", "--author-email", "bob@example.com")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	body := srv.Requests()[len(srv.Requests())-1].Body
	for _, want := range []string{`"principal":"user:bob"`, `"author_name":"Bob"`, `"author_email":"bob@example.com"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("body %s lacks %s", body, want)
		}
	}
}

func TestKeyListShowRevoke(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	r := run(t, srv, nil, "", "key", "create", "--paths", "/hum/docs/", "--name", "docs agent")
	id := r.out(t)["key"].(map[string]any)["key_id"].(string)

	r = run(t, srv, nil, "", "key", "list")
	if r.code != 0 || len(r.out(t)["keys"].([]any)) != 1 {
		t.Fatalf("list: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "key", "show", id, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, id) || !strings.Contains(r.stdout, "docs agent") {
		t.Fatalf("show: exit %d: %s", r.code, r.stdout)
	}
	// without an id: the calling key
	r = run(t, srv, nil, "", "key", "show")
	if r.code != 0 || r.out(t)["principal"] != "user:tester" || srv.Requests()[len(srv.Requests())-1].Path != "/whoami" {
		t.Fatalf("show self: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "key", "revoke", id, "--reason", "rotated")
	if r.code != 0 || r.out(t)["revoked_at"] == nil {
		t.Fatalf("revoke: exit %d: %s", r.code, r.stdout)
	}
	req := srv.Requests()[len(srv.Requests())-1]
	if req.Method != "DELETE" || req.IdempotencyKey == "" {
		t.Fatalf("revoke request %+v", req)
	}
	r = run(t, srv, nil, "", "key", "list", "-H", "--include-revoked")
	if r.code != 0 || !strings.Contains(r.stdout, id) || !strings.Contains(r.stdout, "2026-12-18T01:00:00Z") {
		t.Fatalf("list -H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "key", "revoke", "k_01JFR4XXXXXXXXXXXXXXXXXXXX")
	if r.code != apierr.ExitNotFound || r.errCode(t) != "NOT_FOUND" {
		t.Fatalf("revoke missing: exit %d: %s", r.code, r.stdout)
	}
}

func TestAuthStatus(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	r := run(t, srv, nil, "", "auth", "status", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "user:tester") {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "auth", "set")
	if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
		t.Fatalf("auth set: exit %d: %s", r.code, r.stdout)
	}
}

// A create whose first try already succeeded answers SECRET_NOT_REPLAYABLE
// (D40); hum says which key or webhook to remove before running again.
func TestSecretNotReplayableHint(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	const kid, wid = "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B7Q", "wh_01JFR3ZB8W1V2Q6X7Y8Z9A0B7Q"
	envelope := func(details, next string) clienttest.Failure {
		return clienttest.Failure{Status: 409, RawBody: `{"error":{"code":"SECRET_NOT_REPLAYABLE","message":"already created",` +
			`"next":["` + next + `"],"details":` + details + `,"request_id":"req_1","retryable":false}}`}
	}

	srv.Fail("POST /keys", envelope(`{"key_id":"`+kid+`"}`, "hum key revoke "+kid))
	r := run(t, srv, nil, "", "key", "create", "--paths", "/hum/docs/")
	if r.code != apierr.ExitUsage || r.errCode(t) != "SECRET_NOT_REPLAYABLE" ||
		!strings.Contains(r.stderr, "key "+kid+" was already created") || !strings.Contains(r.stderr, "hum key revoke "+kid) {
		t.Fatalf("json: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}

	srv.Fail("POST /keys", envelope(`{"key_id":"`+kid+`"}`, "hum key revoke "+kid))
	r = run(t, srv, nil, "", "key", "create", "-H", "--paths", "/hum/docs/")
	if r.code != apierr.ExitUsage || !strings.Contains(r.stdout, "hint: key "+kid+" was already created") ||
		!strings.Contains(r.stdout, "run hum key create again") || r.stderr != "" {
		t.Fatalf("-H: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}

	srv.Fail("POST /webhooks", envelope(`{"webhook_id":"`+wid+`"}`, "hum webhook rm "+wid))
	r = run(t, srv, nil, "", "webhook", "add", "https://ci.example.com/hum")
	if r.code != apierr.ExitUsage || r.errCode(t) != "SECRET_NOT_REPLAYABLE" ||
		!strings.Contains(r.stderr, "webhook "+wid+" was already registered") || !strings.Contains(r.stderr, "hum webhook rm "+wid) {
		t.Fatalf("webhook: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}

	// Other errors get no hint.
	srv.Fail("POST /keys", clienttest.Failure{Status: 403, Code: apierr.OpForbidden})
	if r = run(t, srv, nil, "", "key", "create", "--paths", "/hum/docs/"); r.stderr != "" {
		t.Fatalf("hint on another error: %s", r.stderr)
	}
}
