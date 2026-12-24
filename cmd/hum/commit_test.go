package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestCommitCommand(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "old\n", "/hum/gone.md": "x\n"})
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b := write("a.md", "new\n"), write("b.md", "added\n")
	r := run(t, srv, nil, "", "commit", "-m", "kb: register", "/hum/a.md="+a, "/hum/b.md="+b, "--rm", "/hum/gone.md",
		"--idempotency-key", "bot:1")
	if r.code != 0 {
		t.Fatalf("exit %d: %s %s", r.code, r.stdout, r.stderr)
	}
	out := r.out(t)
	if out["merged"] != true || out["seq"] != float64(2) || !strings.HasPrefix(out["draft_id"].(string), "d_") {
		t.Fatalf("output %s", r.stdout)
	}
	for path, want := range map[string]string{"/hum/a.md": "new\n", "/hum/b.md": "added\n"} {
		if got, _ := srv.MainFile(path); got != want {
			t.Fatalf("main %s = %q", path, got)
		}
	}
	if _, ok := srv.MainFile("/hum/gone.md"); ok {
		t.Fatal("gone.md still on main")
	}
	// the request: base pinned to the version read, modify/add/delete with base_blob
	var sent struct {
		Base    string `json:"base"`
		Message string `json:"message"`
		Changes []struct {
			Path, Op string
			BaseBlob *string `json:"base_blob"`
		} `json:"changes"`
	}
	for _, req := range srv.Requests() {
		if req.Method == "POST" && req.Path == "/commit" {
			if req.IdempotencyKey != "bot:1" {
				t.Fatalf("idempotency key %q", req.IdempotencyKey)
			}
			if err := json.Unmarshal([]byte(req.Body), &sent); err != nil {
				t.Fatal(err)
			}
		}
	}
	if sent.Base != "main@1" || sent.Message != "kb: register" || len(sent.Changes) != 3 {
		t.Fatalf("sent %+v", sent)
	}
	ops := map[string]string{}
	for _, c := range sent.Changes {
		ops[c.Path] = c.Op
		if (c.Op == "add") != (c.BaseBlob == nil) {
			t.Fatalf("change %+v", c)
		}
	}
	if ops["/hum/a.md"] != "modify" || ops["/hum/b.md"] != "add" || ops["/hum/gone.md"] != "delete" {
		t.Fatalf("ops %v", ops)
	}
	if *sent.Changes[0].BaseBlob != clienttest.Blob("old\n") {
		t.Fatalf("base_blob %s", *sent.Changes[0].BaseBlob)
	}

	// -H, and the temporary draft shows in draft list --kind commit
	r = run(t, srv, nil, "", "commit", "-H", "-m", "again", "/hum/a.md="+write("a2.md", "newer\n"))
	if r.code != 0 || !strings.Contains(r.stdout, "committed main@3 (temporary draft d_") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "draft", "list", "--kind", "commit", "--state", "merged")
	if r.code != 0 {
		t.Fatalf("draft list: exit %d: %s", r.code, r.stdout)
	}
	var sentList string
	for _, req := range srv.Requests() {
		if req.Method == "GET" && req.Path == "/drafts" {
			sentList = req.Query
		}
	}
	if !strings.Contains(sentList, "kind=commit") {
		t.Fatalf("list query %q", sentList)
	}
}

func TestCommitCommandUsage(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	big := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(big, make([]byte, 1<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"no message":   {"commit", "/hum/a.md=/dev/null"},
		"no files":     {"commit", "-m", "m"},
		"not a pair":   {"commit", "-m", "m", "/hum/a.md"},
		"over 1 MB":    {"commit", "-m", "m", "/hum/a.md=" + big},
		"twice":        {"commit", "-m", "m", "/hum/a.md=/dev/null", "--rm", "/hum/a.md"},
		"rm a missing": {"commit", "-m", "m", "--rm", "/hum/none.md"},
	} {
		t.Run(name, func(t *testing.T) {
			if r := run(t, srv, nil, "", args...); r.code != apierr.ExitUsage {
				t.Fatalf("exit %d: %s %s", r.code, r.stdout, r.stderr)
			}
		})
	}
	for _, req := range srv.Requests() {
		if req.Path == "/commit" {
			t.Fatalf("sent %+v", req)
		}
	}
}
