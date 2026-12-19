package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestAuthSet(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	home := t.TempDir()
	keyFile := filepath.Join(home, "key")
	if err := os.WriteFile(keyFile, []byte(clienttest.Key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := env{"HOME": home, "HUM_KEY": ""}

	r := run(t, srv, e, "", "auth", "set", "--server", srv.URL, "--key-file", keyFile)
	if r.code != 0 || r.out(t)["config_file"] != filepath.Join(home, ".hum", "config.yaml") || r.out(t)["key_file"] != keyFile {
		t.Fatalf("auth set: exit %d: %s", r.code, r.stdout)
	}
	data, _ := os.ReadFile(filepath.Join(home, ".hum", "config.yaml"))
	if strings.Contains(string(data), clienttest.Key) || !strings.Contains(string(data), "key_file: "+keyFile) {
		t.Fatalf("config holds %q", data)
	}
	// Later commands find the server and the key through the file alone.
	r = run(t, nil, e, "", "auth", "status")
	if r.code != 0 || r.out(t)["principal"] != "user:tester" {
		t.Fatalf("auth status: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, nil, e, "", "auth", "set", "--key-file", filepath.Join(home, "missing")); r.code != apierr.ExitUsage {
		t.Fatalf("missing key file: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, nil, e, "", "auth", "set"); r.code != apierr.ExitUsage {
		t.Fatalf("nothing to set: exit %d", r.code)
	}
}

func TestHelpPaths(t *testing.T) {
	r := run(t, nil, nil, "", "help", "paths")
	if r.code != 0 || !strings.Contains(r.stdout, ".hum/local/") || !strings.Contains(r.stdout, "CASE_COLLISION") {
		t.Fatalf("help paths: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, nil, nil, "", "help"); r.code != 0 || !strings.Contains(r.stdout, "hum conflicts") {
		t.Fatalf("help: exit %d", r.code)
	}
	if r = run(t, nil, nil, "", "help", "nope"); r.code != apierr.ExitUsage {
		t.Fatalf("unknown topic: exit %d", r.code)
	}
}

// TestNextHintsExist: every next-step command of a code v0.1 sends names
// a command this hum has (9.10: next commands are copyable).
func TestNextHintsExist(t *testing.T) {
	for code, spec := range apierr.Specs {
		if !spec.V01 && code != apierr.VersionPruned {
			continue
		}
		for _, n := range spec.Next {
			if !strings.HasPrefix(n, "hum ") {
				continue
			}
			words := strings.Fields(n)[1:]
			if words[0] == "<command>" {
				continue
			}
			if !knownCommand(words) {
				t.Errorf("%s: next %q names no hum command", code, n)
			}
		}
	}
}

func knownCommand(words []string) bool {
	name := words[0]
	if name == "help" || name == "mcp" {
		return true
	}
	if _, ok := groups[name]; ok {
		if len(words) < 2 {
			return false
		}
		name += " " + words[1]
	}
	_, ok := commands[name]
	return ok
}
