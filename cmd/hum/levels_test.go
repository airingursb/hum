package main

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// Confidentiality levels in hum's output (13.4, v0.2, #118 I-7).

func TestLsLevelColumn(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a", "/hum/pub/b.md": "bb", "/hum/sec/c.md": "c"})
	defer srv.Close()
	srv.SetLevel("/hum/pub/", clienttest.LevelPublic)
	srv.SetLevel("/hum/sec/", clienttest.LevelRestricted) // concealed, above the caller's internal

	r := run(t, srv, nil, "", "ls", "-H", "/hum/")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	want := []string{
		"TYPE  SIZE  LEVEL         NAME\n",
		"file  1     internal (1)  a.md\n",
		"dir         public (0)    pub/\n",
	}
	for _, w := range want {
		if !strings.Contains(r.stdout, w) {
			t.Errorf("missing %q in\n%s", w, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "sec") {
		t.Errorf("concealed directory listed:\n%s", r.stdout)
	}

	// JSON stays the server body: numbers, no names.
	r = run(t, srv, nil, "", "ls", "/hum/")
	es := r.out(t)["entries"].([]any)
	if e := es[0].(map[string]any); e["name"] != "a.md" || e["level"] != float64(clienttest.LevelInternal) || e["level_name"] != nil {
		t.Fatalf("json entry: %s", r.stdout)
	}

	// GET /levels not readable: bare numbers, no error.
	srv.Fail("GET /levels", clienttest.Failure{Status: 403, Code: apierr.OpForbidden})
	r = run(t, srv, nil, "", "ls", "-H", "/hum/")
	if r.code != 0 || !strings.Contains(r.stdout, "file  1     1      a.md\n") || !strings.Contains(r.stdout, "dir         0      pub/\n") {
		t.Fatalf("without levels: exit %d:\n%s", r.code, r.stdout)
	}
}

func TestLsWithoutLevels(t *testing.T) {
	// A humd before v0.2 sends no level: the table keeps its old columns
	// and GET /levels is not read.
	url := cannedServer(t, map[string]string{
		"GET /api/v1/tree": `{"ref":"main","seq":3,"path":"/hum/","entries":[{"name":"a.md","type":"file","size":4}],"next_cursor":null}`,
	})
	r := run(t, nil, env{"HUM_SERVER": url}, "", "ls", "-H", "/hum/")
	if r.code != 0 || r.stdout != "TYPE  SIZE  NAME\nfile  4     a.md\n" {
		t.Fatalf("exit %d:\n%q", r.code, r.stdout)
	}

	// Nested entries (--depth) get the level too; with GET /levels missing
	// (404 here) the level is a bare number.
	url = cannedServer(t, map[string]string{
		"GET /api/v1/tree": `{"ref":"main","seq":3,"path":"/hum/","entries":[{"name":"d","type":"dir","level":0,` +
			`"children":[{"name":"b.md","type":"file","size":2,"level":1}]}],"next_cursor":null}`,
	})
	r = run(t, nil, env{"HUM_SERVER": url}, "", "ls", "-H", "/hum/", "--depth", "2")
	if want := "TYPE  SIZE  LEVEL  NAME\ndir         0      d/\nfile  2     1        b.md\n"; r.code != 0 || r.stdout != want {
		t.Fatalf("nested: exit %d:\n%q", r.code, r.stdout)
	}
}

func TestPathForbiddenLevelHint(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/docs/a.md": "a\n"})
	defer srv.Close()
	srv.MaxLevel = clienttest.LevelPublic // the default level of /hum/docs/ is internal

	want := "/hum/docs/a.md needs level internal (1); this key has public (0); use a key whose max_level is internal " +
		"or higher (hum key create --max-level internal, from a key that has that level)"
	r := run(t, srv, nil, "", "cat", "-H", "/hum/docs/a.md")
	if r.code != apierr.ExitAuth || !strings.Contains(r.stdout, "\nhint: "+want+"\n") {
		t.Fatalf("-H: exit %d:\n%s", r.code, r.stdout)
	}

	// JSON: stdout is humd's error object as sent; the hint goes to stderr.
	r = run(t, srv, nil, "", "cat", "/hum/docs/a.md")
	d := r.out(t)["error"].(map[string]any)["details"].(map[string]any)
	if r.code != apierr.ExitAuth || d["need_level"] != float64(1) || strings.Contains(r.stdout, "internal") ||
		r.stderr != "hum: "+want+"\n" {
		t.Fatalf("json: exit %d\nstdout %s\nstderr %s", r.code, r.stdout, r.stderr)
	}

	// Neither GET /levels nor GET /whoami readable: numbers, and no claim
	// about the key's level.
	srv.Fail("GET /levels", clienttest.Failure{Status: 403, Code: apierr.OpForbidden})
	srv.Fail("GET /whoami", clienttest.Failure{Status: 403, Code: apierr.OpForbidden})
	r = run(t, srv, nil, "", "cat", "-H", "/hum/docs/a.md")
	if !strings.Contains(r.stdout, "hint: /hum/docs/a.md needs level 1; use a key whose max_level is 1 or higher (hum key create --max-level 1,") {
		t.Fatalf("without lookups:\n%s", r.stdout)
	}
}

func TestPathForbiddenWithoutLevelHasNoHint(t *testing.T) {
	// A concealed path is missing, and a 403 without need_level (a write to
	// a concealed level, the agent condition) gets no level hint and no
	// extra reads.
	srv := clienttest.New(map[string]string{"/hum/sec/a.md": "a\n"})
	defer srv.Close()
	srv.SetLevel("/hum/sec/", clienttest.LevelRestricted)
	n := len(srv.Requests())
	r := run(t, srv, nil, "", "cat", "-H", "/hum/sec/a.md")
	if r.code != apierr.ExitNotFound || strings.Contains(r.stdout, "hint:") || strings.Contains(r.stdout, "level") {
		t.Fatalf("concealed: exit %d:\n%s", r.code, r.stdout)
	}
	if got := len(srv.Requests()) - n; got != 1 {
		t.Fatalf("%d requests, want only GET /files", got)
	}
}

func TestKeyCreateAboveLevelHint(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	r := run(t, srv, nil, "", "key", "create", "--paths", "/hum/", "--max-level", "2", "-H")
	want := "hint: max_level restricted (2) is above this key's max_level internal (1); a key issues keys only up to its own max_level, unless it has admin\n"
	if r.code != apierr.ExitAuth || !strings.Contains(r.stdout, want) {
		t.Fatalf("exit %d:\n%s", r.code, r.stdout)
	}
}

func TestLevelHintText(t *testing.T) {
	one, zero := 1, 0
	levels := &client.LevelList{Levels: []client.LevelDef{{ID: 0, Name: "public"}, {ID: 1, Name: "internal"}}}
	for _, tc := range []struct {
		d    client.PathForbiddenDetails
		l    *client.LevelList
		have *int
		want string
	}{
		{client.PathForbiddenDetails{NeedLevel: &one, PathLevel: &one}, levels, &zero,
			"this path needs level internal (1); this key has public (0); use a key whose max_level is internal or higher (hum key create --max-level internal, from a key that has that level)"},
		{client.PathForbiddenDetails{Need: "issue", NeedLevel: &one}, nil, nil,
			"max_level 1 is above this key's max_level; a key issues keys only up to its own max_level, unless it has admin"},
	} {
		if got := levelHint(tc.d, tc.l, tc.have); got != tc.want {
			t.Errorf("got  %s\nwant %s", got, tc.want)
		}
	}
}

func TestShowHidden(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/sec/a.md": "a\n"})
	defer srv.Close()
	mergeOne(t, srv, "/hum/sec/a.md", "a2\n")
	srv.SetLevel("/hum/sec/", clienttest.LevelRestricted)

	// JSON is the placeholder as sent, also with --patch, which reads no diff.
	n := len(srv.Requests())
	r := run(t, srv, nil, "", "show", "main@2", "--patch")
	m := r.out(t)
	if r.code != 0 || m["hidden"] != true || m["seq"] != float64(2) || m["diff"] != nil || m["files"] != nil {
		t.Fatalf("json: exit %d: %s", r.code, r.stdout)
	}
	reqs := srv.Requests()[n:]
	if len(reqs) != 1 || reqs[0].Path != "/changesets/2" {
		t.Fatalf("requests: %+v", reqs)
	}

	for _, args := range [][]string{{"show", "-H", "main@2"}, {"show", "-H", "2", "--patch"}} {
		n = len(srv.Requests())
		r = run(t, srv, nil, "", args...)
		want := "changeset main@2  (hidden: no readable files)\nat:      2026-12-18T00:00:00Z\n\n" +
			"    a change you cannot see: your key can read none of its files\n"
		if r.code != 0 || r.stdout != want {
			t.Fatalf("%v: exit %d:\n%q", args, r.code, r.stdout)
		}
		if got := len(srv.Requests()) - n; got != 1 {
			t.Fatalf("%v: %d requests, want only GET /changesets/2", args, got)
		}
	}
}
