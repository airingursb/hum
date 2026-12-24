package main

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestAdminPurgeCmd(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	blob := "sha256:" + strings.Repeat("cd", 32)

	// Argument checks, before anything is sent.
	for _, args := range [][]string{
		{"admin", "purge"},
		{"admin", "purge", "/hum/a", "--blob", blob, "--reason", "r"},
		{"admin", "purge", "/hum/a"},                                           // no reason
		{"admin", "purge", "--blob", blob, "--ref", "main@1", "--reason", "r"}, // ref without path
	} {
		if r := run(t, srv, nil, "", args...); r.code != 2 {
			t.Fatalf("%v: exit %d %s", args, r.code, r.stdout)
		}
	}
	if n := len(srv.Requests()); n != 0 {
		t.Fatalf("%d requests sent", n)
	}

	// --dry-run: the preview only.
	r := run(t, srv, nil, "", "admin", "purge", "/hum/conf.txt", "--ref", "main@3", "--dry-run")
	if m := r.out(t); r.code != 0 || m["purged"] != nil {
		t.Fatalf("dry run: exit %d %s", r.code, r.stdout)
	}
	if req := srv.Requests()[0]; req.Path != "/admin/purge:preview" || req.Body != `{"path":"/hum/conf.txt","ref":"main@3"}` || len(srv.Requests()) != 1 {
		t.Fatalf("dry run request %+v", srv.Requests())
	}

	// Without --yes and without a terminal: refused after the preview.
	if r := run(t, srv, nil, "", "admin", "purge", "--blob", blob, "--reason", "leaked a token"); r.code != 2 || !strings.Contains(r.stdout, "--yes") {
		t.Fatalf("no --yes: exit %d %s", r.code, r.stdout)
	}

	// With --yes: purged, the record number is printed.
	r = run(t, srv, nil, "", "admin", "purge", "--blob", blob, "--reason", "leaked a token", "--yes", "--idempotency-key", "pg-1")
	m := r.out(t)
	if r.code != 0 || m["record"] != float64(1001) || m["already"] != false {
		t.Fatalf("purge: exit %d %s", r.code, r.stdout)
	}
	reqs := srv.Requests()
	last := reqs[len(reqs)-1]
	if last.Path != "/admin/purge" || last.IdempotencyKey != "pg-1" || last.Body != `{"blob":"`+blob+`","reason":"leaked a token"}` {
		t.Fatalf("purge request %+v", last)
	}
	r = run(t, srv, nil, "", "admin", "purge", "--blob", blob, "--reason", "again", "--yes", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "was already purged") || !strings.Contains(r.stdout, "record 1001") {
		t.Fatalf("again -H: exit %d %s", r.code, r.stdout)
	}

	// Content still at the head of main: refused before purging, exit 4.
	srv.SetPurgeBlocked("/hum/conf.txt")
	r = run(t, srv, nil, "", "admin", "purge", "--blob", "sha256:"+strings.Repeat("ef", 32), "--reason", "r", "--yes")
	if r.code != 4 || !strings.Contains(r.stdout, "CONTENT_IN_USE") || !strings.Contains(r.stdout, "hum rm /hum/conf.txt") {
		t.Fatalf("blocked: exit %d %s", r.code, r.stdout)
	}
}
