//go:build unix

package store

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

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
