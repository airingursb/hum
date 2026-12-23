package main

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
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
