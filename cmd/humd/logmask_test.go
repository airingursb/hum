package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// maskSecret stands in for the API server's MaskError (I-7): it hashes the
// one concealed path the tests use.
func maskSecret(err error) string {
	return strings.ReplaceAll(err.Error(), "/hum/secret/a.md", "[masked:restricted:0123]")
}

// The log mask key comes from HUM_MASTER_KEY, so it is the same after a
// restart and on every instance; without a master key the API server picks
// a random one.
func TestLogMaskKey(t *testing.T) {
	if logMaskKey(Config{}) != nil {
		t.Fatal("a key without HUM_MASTER_KEY")
	}
	master := bytes.Repeat([]byte{7}, 32)
	a, b := logMaskKey(Config{MasterKey: master}), logMaskKey(Config{MasterKey: master})
	if len(a) == 0 || !bytes.Equal(a, b) {
		t.Fatalf("key not derived the same way twice: %x %x", a, b)
	}
	if bytes.Equal(a, subKey(master, "fs-signed-url")) || bytes.Equal(a, master) {
		t.Fatal("log mask key reuses another key")
	}
}

func TestErrTextNilLogsAsIs(t *testing.T) {
	err := errors.New("copy /hum/open/a.md: boom")
	if got := errText(nil).of(err); got != err.Error() {
		t.Fatalf("nil errText = %q", got)
	}
	if got := errText(maskSecret).of(errors.New("copy /hum/secret/a.md: boom")); got != "copy [masked:restricted:0123]: boom" {
		t.Fatalf("errText = %q", got)
	}
}

// A failed reclassify step is logged through the mask: the job works on
// exactly the restricted directories.
func TestReclassifyLogMasks(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	f := &fakeReclassifier{called: make(chan struct{}, 10),
		script: []stepAnswer{{false, errors.New("copy /hum/secret/a.md: boom")}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- reclassifyLoop(ctx, f, time.Hour, log, maskSecret) }()
	<-f.called
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	out := buf.String()
	if strings.Contains(out, "/hum/secret") || !strings.Contains(out, "[masked:restricted:0123]") {
		t.Fatalf("reclassify log not masked:\n%s", out)
	}
}

// A failed retention step is logged through the mask too.
func TestRetentionLogMasks(t *testing.T) {
	var buf bytes.Buffer
	l := newRetentionLoop(nil, nil, slog.New(slog.NewTextHandler(&buf, nil)))
	l.mask = maskSecret
	if !l.stop(context.Background(), "prune", errors.New("prune /hum/secret/a.md: boom")) {
		t.Fatal("an error did not end the round")
	}
	out := buf.String()
	if strings.Contains(out, "/hum/secret") || !strings.Contains(out, "[masked:restricted:0123]") {
		t.Fatalf("retention log not masked:\n%s", out)
	}
}
