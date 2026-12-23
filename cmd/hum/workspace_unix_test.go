//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// A FIFO in an indexed file's place is not content and not a delete.
func TestWorkspaceFIFOIsNotDeleted(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)
	p := filepath.Join(dir, "a.md")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	out := run(t, srv, env{wdKey: dir}, "", "status").out(t)
	if len(out["changes"].([]any)) != 0 || len(out["unreadable"].([]any)) != 1 {
		t.Fatalf("status = %v", out)
	}
	if r := run(t, srv, env{wdKey: dir}, "", "write"); r.code != apierr.ExitUsage {
		t.Fatalf("write: %d %s", r.code, r.stdout)
	}
}

// A directory that cannot be listed hides its indexed files: they are
// unreadable, not deleted.
func TestWorkspaceUnlistableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads directories whatever their mode")
	}
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n", "/hum/sub/b.md": "b\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)
	sub := filepath.Join(dir, "sub")
	if err := os.Chmod(sub, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(sub, 0o755)
	out := run(t, srv, env{wdKey: dir}, "", "status").out(t)
	if len(out["changes"].([]any)) != 0 {
		t.Fatalf("changes = %v", out["changes"])
	}
	var paths []string
	for _, u := range out["unreadable"].([]any) {
		paths = append(paths, u.(map[string]any)["path"].(string))
	}
	if got := strings.Join(paths, ","); !strings.Contains(got, "/hum/sub/b.md") {
		t.Fatalf("unreadable = %v", got)
	}
	if r := run(t, srv, env{wdKey: dir}, "", "sync"); r.code != apierr.ExitUsage {
		t.Fatalf("sync: %d %s", r.code, r.stdout)
	}
}
