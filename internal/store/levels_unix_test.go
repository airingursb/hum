//go:build unix

package store

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A level file its group or other users can write is refused, with the
// reason; owner-only write is accepted. Whoever can write the file can
// route a restricted level back to the main storage at the next start.
func TestLoadLevelsRefusesGroupOrOtherWritable(t *testing.T) {
	p := filepath.Join(t.TempDir(), "levels.yaml")
	if err := os.WriteFile(p, []byte(proposalLevels), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mode os.FileMode
		ok   bool
	}{
		{0o600, true}, {0o400, true}, {0o640, true}, {0o644, true}, {0o744, true},
		{0o620, false}, {0o602, false}, {0o660, false}, {0o666, false}, {0o622, false},
	} {
		if err := os.Chmod(p, c.mode); err != nil {
			t.Fatal(err)
		}
		_, err := LoadLevels(p)
		if c.ok {
			if err != nil {
				t.Errorf("mode %04o: %v", c.mode, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("mode %04o accepted", c.mode)
			continue
		}
		for _, want := range []string{p, "writable by its group or other users", "main storage", "chmod go-w"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("mode %04o: error %q does not mention %q", c.mode, err, want)
			}
		}
	}
	// Through a symlink the target's mode counts, not the link's.
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link.yaml")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLevels(link); err == nil {
		t.Error("symlink to a world-writable file accepted")
	}
}

// A FIFO as HUM_LEVELS_FILE is refused at once instead of blocking humd's
// startup waiting for a writer.
func TestLoadLevelsFIFO(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "levels.yaml")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := LoadLevels(fifo)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("FIFO: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("LoadLevels blocked on a FIFO")
	}
}
