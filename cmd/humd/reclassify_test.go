package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

func TestLoadConfigReclassify(t *testing.T) {
	base := map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o"}
	c, err := LoadConfig(env(base))
	if err != nil || !c.Reclassify || c.ReclassifyEvery != 30*time.Second {
		t.Fatalf("defaults: on %v every %v err %v", c.Reclassify, c.ReclassifyEvery, err)
	}
	base["HUM_RECLASSIFY"], base["HUM_RECLASSIFY_INTERVAL"] = "off", "5s"
	c, err = LoadConfig(env(base))
	if err != nil || c.Reclassify || c.ReclassifyEvery != 5*time.Second {
		t.Fatalf("off: on %v every %v err %v", c.Reclassify, c.ReclassifyEvery, err)
	}
	base["HUM_RECLASSIFY"], base["HUM_RECLASSIFY_INTERVAL"] = "yes", "-1s"
	_, err = LoadConfig(env(base))
	for _, name := range []string{"HUM_RECLASSIFY:", "HUM_RECLASSIFY_INTERVAL"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("error does not mention %s: %v", name, err)
		}
	}
}

// fakeReclassifier answers steps from a script; after it, done.
type fakeReclassifier struct {
	mu     sync.Mutex
	script []stepAnswer
	calls  int
	called chan struct{}
}

type stepAnswer struct {
	done bool
	err  error
}

func (f *fakeReclassifier) ReclassifyStep(_ context.Context, _ time.Time, budget int) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if budget != reclassifyBudget {
		panic("unexpected budget")
	}
	f.calls++
	select {
	case f.called <- struct{}{}:
	default:
	}
	if len(f.script) == 0 {
		return true, nil
	}
	a := f.script[0]
	f.script = f.script[1:]
	return a.done, a.err
}

func (f *fakeReclassifier) ListReclassify(context.Context, core.Caller, core.ListReclassifyRequest) (core.ReclassifyPage, error) {
	return core.ReclassifyPage{}, nil
}

func (f *fakeReclassifier) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// The loop is started only when HUM_RECLASSIFY is on; it steps while there
// is work, waits after done or an error, and stops with its context.
func TestReclassifyLoop(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f := &fakeReclassifier{called: make(chan struct{}, 100)}
	if reclassifyJob(Config{Reclassify: false, ReclassifyEvery: time.Millisecond}, f, log, nil) != nil {
		t.Fatal("job started with HUM_RECLASSIFY=off")
	}

	// three batches, done; then an error; then done on each tick
	f.script = []stepAnswer{{false, nil}, {false, nil}, {false, nil}, {true, nil}, {false, errors.New("storage down")}}
	job := reclassifyJob(Config{Reclassify: true, ReclassifyEvery: 300 * time.Millisecond}, f, log, nil)
	if job == nil {
		t.Fatal("job not started with HUM_RECLASSIFY=on")
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- job(ctx) }()
	// the first run steps through the four answers without waiting
	deadline := time.After(5 * time.Second)
	for f.count() < 4 {
		select {
		case <-f.called:
		case <-deadline:
			t.Fatalf("only %d steps in the first run", f.count())
		}
	}
	time.Sleep(50 * time.Millisecond)
	if n := f.count(); n != 4 {
		t.Fatalf("%d steps before the first tick, want 4", n)
	}
	// later ticks: the error, then a done step per tick
	for f.count() < 7 {
		select {
		case <-f.called:
		case <-deadline:
			t.Fatalf("only %d steps after ticks", f.count())
		}
	}
	cancel()
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("loop ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not stop with its context")
	}
}
