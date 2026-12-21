package pgcore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// failingStore fails Put for one key and counts how many Puts run at once.
type failingStore struct {
	*memStore
	failKey        string
	inFlight, peak atomic.Int32
}

func (s *failingStore) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	n := s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	for {
		p := s.peak.Load()
		if n <= p || s.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(2 * time.Millisecond) // long enough for writes to overlap
	if key == s.failKey {
		return errors.New("disk full")
	}
	return s.memStore.Put(ctx, key, size, body)
}

func TestPutBlobs(t *testing.T) {
	e := newEnv(t)
	old := []byte("already stored\n")
	if _, _, err := e.svc.putBlob(e.ctx, e.pool, old, 1); err != nil {
		t.Fatal(err)
	}
	var contents [][]byte
	for i := 0; i < 40; i++ {
		contents = append(contents, []byte(fmt.Sprintf("file %d\n", i)))
	}
	contents = append(contents, old, []byte("file 3\n"), []byte("bin\x00ary"))
	store := &failingStore{memStore: e.obj}
	e.svc.objects = store
	hs, err := e.svc.putBlobs(e.ctx, e.pool, contents, levelsOf(len(contents), 1))
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != len(contents) || hs[3] != hs[41] || hs[40] != h(string(old)) {
		t.Fatalf("hashes out of order or not shared")
	}
	metas, err := blobMetas(e.ctx, e.pool, hs)
	if err != nil {
		t.Fatal(err)
	}
	if len(metas) != 42 { // 40 + old + binary; "file 3" twice is one blob
		t.Fatalf("%d blobs rows, want 42", len(metas))
	}
	for i, c := range contents {
		m := metas[hs[i]]
		if m.size != int64(len(c)) || m.isText != (i != 42) || !bytes.Equal(m.gitSHA1, gitBlobSHA1(c)) {
			t.Fatalf("meta of %q: %+v", c, m)
		}
		if got := store.m[blobKey(hs[i], 1, 0)]; !bytes.Equal(got, c) {
			t.Fatalf("object of %q: %q", c, got)
		}
	}
	if p := store.peak.Load(); p < 2 || p > putParallel {
		t.Fatalf("peak concurrent puts %d, want 2..%d", p, putParallel)
	}

	// one failed object write: an error, and no row promises content that
	// is not there
	bad := [][]byte{[]byte("ok one\n"), []byte("fails\n"), []byte("ok two\n")}
	store.failKey = blobKey(h("fails\n"), 1, 0)
	_, err = e.svc.putBlobs(e.ctx, e.pool, bad, levelsOf(len(bad), 1))
	if ce := wantCode(t, err, apierr.Unavailable); ce == nil {
		t.Fatal("want UNAVAILABLE")
	}
	metas, err = blobMetas(e.ctx, e.pool, []core.Hash{h("ok one\n"), h("fails\n"), h("ok two\n")})
	if err != nil || len(metas) != 0 {
		t.Fatalf("rows after a failed batch: %d %v", len(metas), err)
	}
}

func levelsOf(n int, l core.Level) []core.Level {
	out := make([]core.Level, n)
	for i := range out {
		out[i] = l
	}
	return out
}
