package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/client/clienttest"
)

// TestMain lets a test run this test binary as the hum command itself
// (HUM_TEST_AS_MAIN=1, arguments in HUM_TEST_ARGS split on newlines), so
// signal handling in main is tested in a real process.
func TestMain(m *testing.M) {
	if os.Getenv("HUM_TEST_AS_MAIN") == "1" {
		os.Args = append([]string{"hum"}, strings.Split(os.Getenv("HUM_TEST_ARGS"), "\n")...)
		main()
		return
	}
	os.Exit(m.Run())
}

// Ctrl-C or SIGTERM while a write over 1 MB from stdin waits on the
// server: hum exits and its temporary copy of stdin is gone.
func TestWriteRemovesSpoolOnSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGINT or SIGTERM to send on Windows")
	}
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			reached := make(chan struct{}, 1)
			done := make(chan struct{})
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case reached <- struct{}{}:
				default:
				}
				select { // hang until the client gives up
				case <-r.Context().Done():
				case <-done:
				}
			}))
			defer ts.Close()
			defer close(done)

			tmp := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = append(os.Environ(), "HUM_TEST_AS_MAIN=1",
				"HUM_TEST_ARGS="+strings.Join([]string{"write", "/hum/big.bin", "--draft", "d_x"}, "\n"),
				"TMPDIR="+tmp, "HOME="+t.TempDir(), "HUM_CONFIG="+filepath.Join(tmp, "none.yaml"),
				"HUM_SERVER="+ts.URL, "HUM_KEY="+clienttest.Key, "HUM_KEY_FILE=")
			cmd.Stdin = bytes.NewReader(bytes.Repeat([]byte("s"), 2<<20))
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-reached:
			case <-time.After(20 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("hum never reached the server: %s", out.String())
			}
			spools, _ := filepath.Glob(filepath.Join(tmp, "hum-write-*"))
			if len(spools) != 1 {
				t.Fatalf("want one spooled copy of stdin while the upload waits, got %v", spools)
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			select {
			case <-exited:
			case <-time.After(20 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("hum did not exit on %s: %s", sig, out.String())
			}
			if left, _ := filepath.Glob(filepath.Join(tmp, "hum-write-*")); len(left) != 0 {
				t.Fatalf("spooled copy left behind after %s: %v", sig, left)
			}
		})
	}
}
