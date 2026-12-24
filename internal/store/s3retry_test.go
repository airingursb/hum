package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// flakyS3 sits in front of fakeS3 and answers the next fails[i] requests
// with the given failure before letting one through.
type flakyS3 struct {
	next  http.Handler
	mu    sync.Mutex
	queue []string // "503", "429", "SlowDown", "reset", "cut"
	seen  []string // method + " " + path of every request
	puts  [][]byte // bodies of PUTs that reached the handler
}

func (f *flakyS3) fail(n int, how string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < n; i++ {
		f.queue = append(f.queue, how)
	}
}

// count is how many requests with method have arrived since seen was last
// cleared. The aborted PUT of an earlier step may still arrive late, so a
// step counts its own method only.
func (f *flakyS3) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.seen {
		if strings.HasPrefix(r, method+" ") {
			n++
		}
	}
	return n
}

// reset forgets the requests seen so far.
func (f *flakyS3) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = nil
}

func (f *flakyS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.seen = append(f.seen, r.Method+" "+r.URL.Path)
	var how string
	if len(f.queue) > 0 {
		how, f.queue = f.queue[0], f.queue[1:]
	}
	f.mu.Unlock()
	var body []byte
	if r.Method == http.MethodPut {
		body, _ = io.ReadAll(r.Body)
		f.mu.Lock()
		f.puts = append(f.puts, body)
		f.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	switch how {
	case "":
		f.next.ServeHTTP(w, r)
	case "503", "429":
		st, _ := strconv.Atoi(how)
		w.WriteHeader(st)
	case "SlowDown":
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<Error><Code>SlowDown</Code><Message>Please reduce your request rate.</Message></Error>`)
	case "reset":
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		c.Close()
	case "cut":
		// Say the full length, send half, drop the connection.
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "01234")
		hj, _ := w.(http.Hijacker)
		c, buf, _ := hj.Hijack()
		_ = buf.Flush()
		c.Close()
	}
}

func newFlakyS3Store(t *testing.T) (*S3Store, *flakyS3, *[]time.Duration) {
	t.Helper()
	fake, _ := newFakeS3(t)
	fl := &flakyS3{next: fake}
	srv := httptest.NewServer(fl)
	t.Cleanup(srv.Close)
	s := newFakeS3Store(t, fake, srv)
	var waits []time.Duration
	s.sleep = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return ctx.Err()
	}
	return s, fl, &waits
}

func TestS3RetriesThrottlingAndResets(t *testing.T) {
	ctx := context.Background()
	s, fl, waits := newFlakyS3Store(t)

	// PUT: 503, SlowDown, a reset, then through; every attempt sends the
	// whole body from the start.
	fl.fail(1, "503")
	fl.fail(1, "SlowDown")
	fl.fail(1, "reset")
	if err := s.Put(ctx, "blobs/l1/aa/bb/x", 10, bytes.NewReader([]byte("0123456789"))); err != nil {
		t.Fatalf("Put after transient failures: %v", err)
	}
	for i, b := range fl.puts {
		if string(b) != "0123456789" && !(i == 2 && len(b) <= 10) {
			t.Fatalf("attempt %d sent %q", i, b)
		}
	}
	if len(*waits) != 3 {
		t.Fatalf("waits %v", *waits)
	}
	for i, d := range *waits {
		if hi := min(s3RetryFirstWait<<i, s3RetryMaxWait); d < hi/2 || d > hi {
			t.Fatalf("wait %d = %s, want in [%s, %s]", i, d, hi/2, hi)
		}
	}

	// GET: 429, then a body cut mid-way, then whole.
	*waits = nil
	fl.fail(1, "429")
	fl.fail(1, "cut")
	rc, err := s.Get(ctx, "blobs/l1/aa/bb/x")
	if err != nil {
		t.Fatalf("Get after transient failures: %v", err)
	}
	if b, _ := io.ReadAll(rc); string(b) != "0123456789" {
		t.Fatalf("Get = %q", b)
	}
	if len(*waits) != 2 {
		t.Fatalf("Get waits %v", *waits)
	}

	// HEAD, DELETE, COPY and ranged GET retry too.
	for name, call := range map[string]func() error{
		"exists": func() error {
			ok, err := s.Exists(ctx, "blobs/l1/aa/bb/x")
			if err == nil && !ok {
				err = errors.New("not found")
			}
			return err
		},
		"copy":   func() error { return s.Copy(ctx, "blobs/l1/aa/bb/x", "blobs/l2/aa/bb/x") },
		"range":  func() error { _, err := s.GetRange(ctx, "blobs/l1/aa/bb/x", 2, 3); return err },
		"delete": func() error { return s.Delete(ctx, "blobs/l2/aa/bb/x") },
	} {
		fl.fail(2, "503")
		if err := call(); err != nil {
			t.Fatalf("%s after two 503s: %v", name, err)
		}
	}
}

func TestS3DoesNotRetryWhatCannotChange(t *testing.T) {
	ctx := context.Background()
	s, fl, waits := newFlakyS3Store(t)

	// Not found: one request, ErrNotFound.
	fl.reset()
	if _, err := s.Get(ctx, "blobs/l1/aa/bb/missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing = %v", err)
	}
	if fl.count(http.MethodGet) != 1 || len(*waits) != 0 {
		t.Fatalf("not-found retried: %d %v", fl.count(http.MethodGet), *waits)
	}
	// A body that cannot rewind is sent once.
	fl.fail(1, "503")
	if err := s.Put(ctx, "blobs/l1/aa/bb/z", 3, io.MultiReader(strings.NewReader("abc"))); err == nil {
		t.Fatal("non-seekable body retried")
	}
	// A body shorter than size is the caller's mistake.
	if err := s.Put(ctx, "blobs/l1/aa/bb/y", 10, bytes.NewReader([]byte("short"))); !errors.Is(err, ErrSizeMismatch) {
		t.Fatalf("short body = %v", err)
	}
	if len(*waits) != 0 {
		t.Fatalf("size mismatch retried: %v", *waits)
	}
	// Retries stop after s3RetryAttempts.
	fl.reset()
	*waits = nil
	fl.fail(s3RetryAttempts+2, "503")
	if _, err := s.Exists(ctx, "blobs/l1/aa/bb/x"); err == nil {
		t.Fatal("Exists through endless 503s succeeded")
	}
	if n := fl.count(http.MethodHead); n != s3RetryAttempts {
		t.Fatalf("%d requests, want %d", n, s3RetryAttempts)
	}
	fl.mu.Lock()
	fl.queue = nil
	fl.mu.Unlock()
	// A cancelled context stops the retries.
	cctx, cancel := context.WithCancel(ctx)
	s.sleep = func(ctx context.Context, d time.Duration) error { cancel(); return sleepCtx(ctx, d) }
	fl.reset()
	fl.fail(3, "503")
	if _, err := s.Exists(cctx, "blobs/l1/aa/bb/x"); err == nil || fl.count(http.MethodHead) != 1 {
		t.Fatalf("after cancel: %v, %d requests", err, fl.count(http.MethodHead))
	}
	fl.mu.Lock()
	fl.queue = nil
	fl.mu.Unlock()
	// The total wait stays inside RetryFor (real sleeps: the budget is
	// measured on the clock).
	s.retryFor = 150 * time.Millisecond
	var slept time.Duration
	s.sleep = func(ctx context.Context, d time.Duration) error { slept += d; return sleepCtx(ctx, d) }
	fl.fail(s3RetryAttempts, "503")
	_, _ = s.Exists(ctx, "blobs/l1/aa/bb/x")
	if slept > 150*time.Millisecond {
		t.Fatalf("waited %s past a 150ms budget", slept)
	}
}
