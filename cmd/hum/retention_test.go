package main

import (
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestRetentionStatusCmd(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()

	r := run(t, srv, nil, "", "retention", "status", "hum")
	m := r.out(t)
	if r.code != 0 || m["ok"] != true || m["repo"] != "/hum/" || m["enabled"] != false || m["hold_until"] != nil {
		t.Fatalf("status: exit %d: %s", r.code, r.stdout)
	}
	if req := srv.Requests()[0]; req.Method != "GET" || req.Path != "/admin/retention" || req.Query != "repo=hum" {
		t.Fatalf("request: %+v", req)
	}
	// "/hum/" and "/hum" name the same repo.
	if r = run(t, srv, nil, "", "retention", "status", "/hum/"); r.code != 0 {
		t.Fatalf("/hum/: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "retention", "status", "hum", "-H")
	for _, want := range []string{"repo:      /hum/", "job:       off (HUM_RETENTION is not on", "hold:      none",
		"pruned:    0 versions in 0 ranges", "content (all repos): 0 waiting for the grace period (0 B), 0 deleted"} {
		if !strings.Contains(r.stdout, want) {
			t.Fatalf("-H lacks %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "deleting:") {
		t.Fatalf("no hold, no pause line:\n%s", r.stdout)
	}

	srv.SetRetentionEnabled(true)
	srv.PruneHistory("/hum/x.json", 1, 2)
	until := time.Now().Add(72 * time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
	if r = run(t, srv, nil, "", "retention", "hold", "hum", "--until", until, "--reason", "fix rule"); r.code != 0 {
		t.Fatalf("hold: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "retention", "status", "hum", "-H")
	for _, want := range []string{"job:       on", "hold:      until " + until + " (fix rule)",
		"deleting:  paused for every repo while some repo is on hold"} {
		if !strings.Contains(r.stdout, want) {
			t.Fatalf("held -H lacks %q:\n%s", want, r.stdout)
		}
	}

	for _, args := range [][]string{{"retention", "status"}, {"retention", "status", "a", "b"}, {"retention", "status", "a/b"}} {
		if r = run(t, srv, nil, "", args...); r.code != apierr.ExitUsage {
			t.Errorf("%v: exit %d: %s", args, r.code, r.stdout)
		}
	}
	if r = run(t, srv, nil, "", "retention", "status", "nope"); r.code != apierr.ExitNotFound || r.errCode(t) != "NOT_FOUND" {
		t.Fatalf("unknown repo: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "retention"); r.code != apierr.ExitUsage || !strings.Contains(r.stdout, "show, status, hold or release") {
		t.Fatalf("no subcommand: %s", r.stdout)
	}
	srv.NoAdmin = true
	if r = run(t, srv, nil, "", "retention", "status", "hum"); r.code != apierr.ExitAuth || r.errCode(t) != "OP_FORBIDDEN" {
		t.Fatalf("no admin: exit %d: %s", r.code, r.stdout)
	}
}

func TestRetentionHoldRelease(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()

	until := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
	r := run(t, srv, nil, "", "retention", "hold", "/hum/", "--until", until, "--reason", "rollback window", "--idempotency-key", "h-1")
	if r.code != 0 || r.out(t)["hold_until"] != until || r.out(t)["hold_reason"] != "rollback window" || r.out(t)["reclaim_held"] != true {
		t.Fatalf("hold: exit %d: %s", r.code, r.stdout)
	}
	req := srv.Requests()[0]
	if req.Method != "POST" || req.Path != "/admin/retention:hold" || req.IdempotencyKey != "h-1" ||
		req.Body != `{"repo":"hum","until":"`+until+`","reason":"rollback window"}` {
		t.Fatalf("request: %+v", req)
	}

	// A span from now: 14d is 14 times 24 hours, sent as a UTC time.
	now := time.Date(2026, 12, 19, 10, 30, 15, 0, time.FixedZone("CST", 8*3600))
	got, err := holdUntil("14d", now)
	if err != nil || got != "2027-01-02T02:30:15Z" {
		t.Fatalf("14d = %q %v", got, err)
	}
	if got, err = holdUntil("90m", now); err != nil || got != "2026-12-19T04:00:15Z" {
		t.Fatalf("90m = %q %v", got, err)
	}
	if got, err = holdUntil("2027-01-02T08:00:00+08:00", now); err != nil || got != "2027-01-02T00:00:00Z" {
		t.Fatalf("time = %q %v", got, err)
	}
	for _, bad := range []string{"tomorrow", "0h", "-2d", "1.5d", "2027-01-02"} {
		if _, err := holdUntil(bad, now); err == nil {
			t.Errorf("--until %s: want an error", bad)
		}
	}
	r = run(t, srv, nil, "", "retention", "hold", "hum", "--until", "72h", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "holding /hum/ until ") ||
		!strings.Contains(r.stdout, "no pruned content is deleted for any repo") || !strings.Contains(r.stdout, "next: hum retention release hum") {
		t.Fatalf("hold -H: exit %d: %s", r.code, r.stdout)
	}
	if end := srv.HoldUntil("hum"); end.Before(time.Now().Add(71*time.Hour)) || end.After(time.Now().Add(73*time.Hour)) {
		t.Fatalf("72h held until %s", end)
	}

	for _, args := range [][]string{
		{"retention", "hold", "hum"},                            // no --until
		{"retention", "hold", "hum", "--until", "soon"},         // bad --until
		{"retention", "hold", "--until", "1h"},                  // no repo
		{"retention", "hold", "a/b", "--until", "1h"},           // bad repo
		{"retention", "release"},                                // no repo
		{"retention", "release", "hum", "kb"},                   // two repos
		{"retention", "hold", "hum", "--until", "1h", "--nope"}, // unknown flag
	} {
		if r = run(t, srv, nil, "", args...); r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
			t.Errorf("%v: exit %d: %s", args, r.code, r.stdout)
		}
	}
	n := len(srv.Requests())
	// The server refuses a past time or a hold beyond its maximum.
	if r = run(t, srv, nil, "", "retention", "hold", "hum", "--until", "2020-01-01T00:00:00Z"); r.code != apierr.ExitUsage ||
		r.errCode(t) != "INVALID_ARGUMENT" || len(srv.Requests()) != n+1 {
		t.Fatalf("past: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "retention", "hold", "hum", "--until", "60d"); r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
		t.Fatalf("too far: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "retention", "release", "hum", "--idempotency-key", "r-1")
	if r.code != 0 || r.out(t)["hold_until"] != nil || r.out(t)["reclaim_held"] != false {
		t.Fatalf("release: exit %d: %s", r.code, r.stdout)
	}
	if last := srv.Requests()[len(srv.Requests())-1]; last.Body != `{"repo":"hum"}` || last.IdempotencyKey != "r-1" {
		t.Fatalf("release request: %+v", last)
	}
	r = run(t, srv, nil, "", "retention", "release", "hum", "-H")
	if r.code != 0 || r.stdout != "released /hum/: pruning resumes on the next round\n" {
		t.Fatalf("release -H: exit %d: %q", r.code, r.stdout)
	}

	// Releasing one repo while another is held: deletion stays paused.
	run(t, srv, nil, "", "repo", "create", "kb")
	if r = run(t, srv, nil, "", "retention", "hold", "kb", "--until", "1h"); r.code != 0 {
		t.Fatalf("hold kb: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "retention", "release", "hum", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "deleting pruned content stays paused: another repo is on hold") {
		t.Fatalf("release with another hold: exit %d: %s", r.code, r.stdout)
	}

	srv.NoAdmin = true
	if r = run(t, srv, nil, "", "retention", "release", "hum"); r.code != apierr.ExitAuth {
		t.Fatalf("no admin: exit %d: %s", r.code, r.stdout)
	}
}

// hum log folds versions the retention policy pruned into one line (8.6);
// --expand lists them; the JSON output is the server's page as is.
func TestLogPruned(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/s.json": "1"})
	defer srv.Close()
	for _, v := range []string{"2", "3", "4"} {
		mergeOne(t, srv, "/hum/s.json", v)
	}
	srv.PruneHistory("/hum/s.json", 1, 3)

	r := run(t, srv, nil, "", "log", "/hum/s.json", "-H")
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	if r.code != 0 || len(lines) != 5 {
		t.Fatalf("-H: exit %d:\n%s", r.code, r.stdout)
	}
	if !strings.HasPrefix(lines[1], "main@4 ") || !strings.HasPrefix(lines[2], "main@3 ") {
		t.Fatalf("changes first:\n%s", r.stdout)
	}
	if f := strings.Fields(lines[3]); len(f) < 4 || f[0] != "main@1..main@3" || f[1] != "pruned" || f[2] != "2026-12-18T00:00:00Z" ||
		!strings.HasSuffix(lines[3], "2 changes pruned by retention") {
		t.Fatalf("folded line %q", lines[3])
	}
	if lines[4] != "pruned: the content of those versions is gone; who changed it and when is kept (hum log /hum/s.json --expand)" {
		t.Fatalf("hint %q", lines[4])
	}

	r = run(t, srv, nil, "", "log", "/hum/s.json")
	entries := r.out(t)["entries"].([]any)
	if len(entries) != 3 || entries[2].(map[string]any)["kind"] != "pruned" ||
		entries[2].(map[string]any)["pruned"].(map[string]any)["changes"] != 2.0 {
		t.Fatalf("json: %s", r.stdout)
	}

	r = run(t, srv, nil, "", "log", "/hum/s.json", "--expand", "-H")
	if r.code != 0 || strings.Contains(r.stdout, "pruned") || !strings.Contains(r.stdout, "main@1 ") || !strings.Contains(r.stdout, "main@2 ") {
		t.Fatalf("--expand -H: exit %d:\n%s", r.code, r.stdout)
	}
	if q := srv.Requests()[len(srv.Requests())-1].Query; !strings.Contains(q, "expand=true") {
		t.Fatalf("query %q", q)
	}

	// One pruned change: singular.
	srv.PruneHistory("/hum/s.json", 3, 4)
	r = run(t, srv, nil, "", "log", "/hum/s.json", "-H")
	if !strings.Contains(r.stdout, "main@3..main@4") || !strings.Contains(r.stdout, "1 change pruned by retention") {
		t.Fatalf("singular:\n%s", r.stdout)
	}

	// Reading a pruned version: 410, exit 5, next points at the oldest kept.
	r = run(t, srv, nil, "", "cat", "/hum/s.json", "--ref", "main@2")
	if r.code != apierr.ExitNotFound || r.errCode(t) != "VERSION_PRUNED" ||
		!strings.Contains(r.stdout, `"next":["hum cat /hum/s.json --ref main@4","hum log /hum/s.json"]`) {
		t.Fatalf("cat pruned: exit %d: %s", r.code, r.stdout)
	}
}

// retention.pruned is one of the types hum events takes.
func TestEventsRetentionPruned(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/s.json": "1"})
	defer srv.Close()
	mergeOne(t, srv, "/hum/s.json", "2")
	srv.PruneHistory("/hum/s.json", 1, 2)

	r := run(t, srv, nil, "", "events", "--types", "retention.pruned")
	evs := r.out(t)["events"].([]any)
	if r.code != 0 || len(evs) != 1 || evs[0].(map[string]any)["type"] != "retention.pruned" ||
		evs[0].(map[string]any)["actor"].(map[string]any)["principal"] != "app:humd" {
		t.Fatalf("events: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "events", "--types", "retention.pruned", "--prefix", "/hum/other/"); len(r.out(t)["events"].([]any)) != 0 {
		t.Fatalf("prefix filter: %s", r.stdout)
	}
}

// An Nd span is bounded before days*24h can overflow, and a fractional day
// says what to write instead.
func TestHoldUntilDays(t *testing.T) {
	now := time.Date(2026, 12, 19, 2, 30, 15, 0, time.UTC)
	want := now.Add(36500 * 24 * time.Hour).Format(time.RFC3339)
	if got, err := holdUntil("36500d", now); err != nil || got != want || !strings.HasPrefix(got, "2126-") {
		t.Fatalf("36500d = %q %v, want %s", got, err, want)
	}
	// 106752d and more would overflow a Duration (wrapping to a past or
	// wrong time) if multiplied unchecked.
	for _, v := range []string{"36501d", "106752d", "9223372036854775807d"} {
		_, err := holdUntil(v, now)
		if err == nil || !strings.Contains(err.Error(), "at most 36500d") || !strings.Contains(err.Error(), "RFC 3339") {
			t.Errorf("--until %s: %v", v, err)
		}
	}
	// Not a whole number of days (99999999999999999999 does not fit an int):
	// the message points at hours and at an RFC 3339 time.
	for _, v := range []string{"1.5d", "99999999999999999999d", "d"} {
		_, err := holdUntil(v, now)
		if err == nil || !strings.Contains(err.Error(), "36h") || !strings.Contains(err.Error(), "RFC 3339") {
			t.Errorf("--until %s: %v", v, err)
		}
	}
}
