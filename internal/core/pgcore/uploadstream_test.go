package pgcore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// countingReader counts the bytes read from it, optionally failing after
// failAfter bytes.
type countingReader struct {
	r         io.Reader
	n         atomic.Int64
	failAfter int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.failAfter > 0 && c.n.Load() >= c.failAfter {
		return 0, errors.New("connection reset")
	}
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// errAtEnd yields its content, then an error instead of io.EOF.
type errAtEnd struct{ r io.Reader }

func (e *errAtEnd) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == io.EOF {
		return n, errors.New("connection reset")
	}
	return n, err
}

// spyStore records how much of the body had been read when Put started.
type spyStore struct {
	*memStore
	body    *countingReader
	atStart int64
}

func (s *spyStore) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	if s.body != nil {
		s.atStart = s.body.n.Load()
	}
	return s.memStore.Put(ctx, key, size, body)
}

// #85: Upload hands the body to the object store as it arrives instead of
// reading it first, and records the same git sha1 and text flag as the
// whole-buffer functions.
func TestUploadStreams(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	spy := &spyStore{memStore: e.obj}
	svc, err := New(Config{Pool: e.pool, Objects: spy, Merger: &testMerger{}})
	must(t, err)
	d := e.open(a, "stream")

	text := []byte(strings.Repeat("line of text\n", 2000))
	text[9000] = 0 // a NUL past the first 8000 bytes: still text
	bin := []byte(strings.Repeat("x", 5000))
	bin[100] = 0
	for name, content := range map[string][]byte{"text": text, "binary": bin, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			spy.body = &countingReader{r: bytes.NewReader(content)}
			r, err := svc.Upload(e.ctx, a, d.Draft.ID, core.Hash(h(string(content))), int64(len(content)), spy.body)
			must(t, err)
			if spy.atStart != 0 {
				t.Fatalf("%d bytes read before the object store got the body", spy.atStart)
			}
			var git []byte
			var isTxt bool
			must(t, e.pool.QueryRow(e.ctx, `SELECT git_sha1, is_text FROM uploads WHERE upload_id = $1`, r.UploadID).Scan(&git, &isTxt))
			if !bytes.Equal(git, gitBlobSHA1(content)) || isTxt != isText(content) || r.IsText != isText(content) {
				t.Fatalf("git %x is_text %v, want %x %v", git, isTxt, gitBlobSHA1(content), isText(content))
			}
		})
	}
}

// A body that is not what was declared leaves no object and no upload row.
func TestUploadStreamMismatch(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	d := e.open(a, "mismatch")
	body := strings.Repeat("content\n", 1000)
	sum, size := h(body), int64(len(body))
	cases := []struct {
		name string
		sum  core.Hash
		r    io.Reader
		code apierr.Code
	}{
		{"wrong hash", h("other"), strings.NewReader(body), apierr.HashMismatch},
		{"short", sum, strings.NewReader(body[:100]), apierr.HashMismatch},
		{"long", sum, strings.NewReader(body + "more"), apierr.HashMismatch},
		{"read error", sum, &countingReader{r: strings.NewReader(body), failAfter: 4096}, apierr.InvalidArgument},
		{"error after the content", sum, &errAtEnd{r: strings.NewReader(body)}, apierr.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := e.obj.count()
			_, err := e.svc.Upload(e.ctx, a, d.Draft.ID, tc.sum, size, tc.r)
			wantCode(t, err, tc.code)
			if n := e.obj.count(); n != before {
				t.Fatalf("objects %d -> %d", before, n)
			}
		})
	}
	var rows int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM uploads`).Scan(&rows))
	if rows != 0 {
		t.Fatalf("%d upload rows", rows)
	}
	// the hash and size of what was read are reported
	_, err := e.svc.Upload(e.ctx, a, d.Draft.ID, sum, size, strings.NewReader(body[:100]))
	det := wantCode(t, err, apierr.HashMismatch).Details.(*core.HashMismatchDetails)
	if det.Size != 100 || det.Actual != h(body[:100]) || det.Declared != sum {
		t.Fatalf("details %+v", det)
	}
}

// exactStore reads exactly size bytes, as a store that trusts the declared
// length does, so Upload's probe after Put is what sees the rest.
type exactStore struct{ *memStore }

func (s exactStore) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	return s.memStore.Put(ctx, key, size, io.LimitReader(body, size))
}

func TestUploadProbeAfterExactPut(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	svc, err := New(Config{Pool: e.pool, Objects: exactStore{e.obj}, Merger: &testMerger{}})
	must(t, err)
	d := e.open(a, "exact")
	body := strings.Repeat("content\n", 100)
	sum, size := h(body), int64(len(body))
	for name, tc := range map[string]struct {
		r    io.Reader
		code apierr.Code
	}{
		"longer body":             {strings.NewReader(body + "x"), apierr.HashMismatch},
		"error after the content": {&errAtEnd{r: strings.NewReader(body)}, apierr.InvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			before := e.obj.count()
			_, err := svc.Upload(e.ctx, a, d.Draft.ID, sum, size, tc.r)
			wantCode(t, err, tc.code)
			if n := e.obj.count(); n != before {
				t.Fatalf("objects %d -> %d", before, n)
			}
		})
	}
}
