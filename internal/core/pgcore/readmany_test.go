package pgcore

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// slowStore delays every Get, counts how many run at once, and fails Gets
// of keys in fail.
type slowStore struct {
	*memStore
	delay    time.Duration
	inFlight atomic.Int32
	maxSeen  atomic.Int32
	gets     atomic.Int32
	mu       sync.Mutex
	fail     map[string]bool
}

func (s *slowStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	n := s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	for {
		m := s.maxSeen.Load()
		if n <= m || s.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	s.gets.Add(1)
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.mu.Lock()
	bad := s.fail[key]
	s.mu.Unlock()
	if bad {
		return nil, errors.New("object store: throttled")
	}
	return s.memStore.Get(ctx, key)
}

// ReadFiles reads object storage in parallel, at most readConcurrency at a
// time, each content once, and answers in request order.
func TestReadFilesReadsInParallel(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	const n = 60
	var ch []core.Change
	for i := 0; i < n; i++ {
		ch = append(ch, put(fmt.Sprintf("/kb/f%02d.md", i), fmt.Sprintf("file %d\nline two\n", i)))
	}
	ch = append(ch, put("/kb/same-a.md", "same\n"), put("/kb/same-b.md", "same\n"))
	e.commit(a, ch...)

	slow := &slowStore{memStore: e.obj, delay: 50 * time.Millisecond}
	e.svc.objects = slow
	var specs []core.FileReadSpec
	for i := n - 1; i >= 0; i-- { // not the order they were written
		specs = append(specs, core.FileReadSpec{Path: fmt.Sprintf("/kb/f%02d.md", i)})
	}
	specs = append(specs,
		core.FileReadSpec{Path: "/kb/f07.md", Lines: []core.LineRange{{From: 2, To: 2}}}, // same content as an item above
		core.FileReadSpec{Path: "/kb/missing.md"},
		core.FileReadSpec{Path: "/kb/same-a.md"}, core.FileReadSpec{Path: "/kb/same-b.md"})
	start := time.Now()
	r, err := e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Files: specs})
	took := time.Since(start)
	must(t, err)
	if len(r.Files) != len(specs) {
		t.Fatalf("%d results for %d items", len(r.Files), len(specs))
	}
	for i := 0; i < n; i++ {
		f := r.Files[i]
		want := fmt.Sprintf("file %d\nline two\n", n-1-i)
		if f.Path != specs[i].Path || !f.Exists || string(f.Content) != want {
			t.Fatalf("item %d: %s %v %q", i, f.Path, f.Exists, f.Content)
		}
	}
	if got := r.Files[n]; len(got.Ranges) != 1 || got.Ranges[0].Text != "line two\n" || got.Content != nil {
		t.Fatalf("line range item %+v", got)
	}
	if r.Files[n+1].Exists || string(r.Files[n+2].Content) != "same\n" || string(r.Files[n+3].Content) != "same\n" {
		t.Fatalf("tail %+v", r.Files[n+1:])
	}
	if g := slow.gets.Load(); g != n+1 { // 60 files + one shared content; f07 twice and same-a/b read once each
		t.Fatalf("%d object reads, want %d", g, n+1)
	}
	if m := slow.maxSeen.Load(); m < 2 || m > readConcurrency {
		t.Fatalf("%d reads at once, want 2..%d", m, readConcurrency)
	}
	if serial := time.Duration(n+1) * slow.delay; took > serial/2 {
		t.Fatalf("took %s; one by one is %s", took, serial)
	}
}

// A failing object read is still the retryable 503 of the item it belongs
// to, and the first failing item in request order decides the answer, as
// when items were read one by one: an earlier NOT_TEXT wins over a later
// read failure.
func TestReadFilesParallelErrors(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/a.md", "a\n"), put("/kb/b.md", "b\n"), core.Change{Path: "/kb/bin", Op: core.OpAdd, Content: []byte{0, 1, 2, 0}})
	slow := &slowStore{memStore: e.obj, delay: 10 * time.Millisecond, fail: map[string]bool{}}
	e.svc.objects = slow
	slow.mu.Lock()
	for k := range e.obj.m {
		if hb := h("b\n"); strings.HasSuffix(k, hex.EncodeToString(hb[:])) {
			slow.fail[k] = true
		}
	}
	slow.mu.Unlock()
	if len(slow.fail) != 1 {
		t.Fatalf("object of b.md not found among %d keys", len(e.obj.m))
	}
	_, err := e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Files: []core.FileReadSpec{{Path: "/kb/a.md"}, {Path: "/kb/b.md"}}})
	wantCode(t, err, apierr.Unavailable)
	_, err = e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Files: []core.FileReadSpec{
		{Path: "/kb/a.md"}, {Path: "/kb/bin", Lines: []core.LineRange{{From: 1, To: 1}}}, {Path: "/kb/b.md"}}})
	wantCode(t, err, apierr.NotText)
}
