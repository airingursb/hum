package store

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/auth"
)

func TestULIDEncoding(t *testing.T) {
	if got := encodeULID(0, [10]byte{}); got != strings.Repeat("0", 26) {
		t.Fatalf("zero = %s", got)
	}
	var ff [10]byte
	for i := range ff {
		ff[i] = 0xff
	}
	if got := encodeULID(1<<48-1, ff); got != "7"+strings.Repeat("Z", 25) {
		t.Fatalf("max = %s", got)
	}
	// The first 10 characters are the millisecond timestamp.
	ms := uint64(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC).UnixMilli())
	if got := decodeTime(encodeULID(ms, ff)); got != ms {
		t.Fatalf("time round trip = %d, want %d", got, ms)
	}
}

func TestULIDsMonotonic(t *testing.T) {
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	// A random source that always returns the same bytes, so only the
	// increment can make IDs in one millisecond differ.
	g := NewULIDs(func() time.Time { return now }, bytes.NewReader(bytes.Repeat([]byte{0x42}, 1<<10)))
	prev := ""
	for i := 0; i < 50; i++ {
		id := g.New("d")
		if !strings.HasPrefix(id, "d_") || !auth.ValidULID(id[2:]) {
			t.Fatalf("bad id %q", id)
		}
		if id <= prev {
			t.Fatalf("not increasing: %s after %s", id, prev)
		}
		if decodeTime(id[2:]) != uint64(now.UnixMilli()) {
			t.Fatalf("time part of %s", id)
		}
		prev = id
	}
	// Clock steps back: still increasing.
	now = now.Add(-time.Second)
	if id := g.New("d"); id <= prev {
		t.Fatalf("clock step back broke order: %s after %s", id, prev)
	}
}

func TestULIDsIncrementOverflow(t *testing.T) {
	now := time.UnixMilli(1000)
	g := NewULIDs(func() time.Time { return now }, nil)
	_ = g.New("k")
	for i := range g.lastRnd {
		g.lastRnd[i] = 0xff
	}
	id := g.New("k")
	if decodeTime(id[2:]) != 1001 {
		t.Fatalf("overflow did not move to the next millisecond: %s", id)
	}
}

func TestULIDsConcurrent(t *testing.T) {
	g := NewULIDs(nil, nil)
	var mu sync.Mutex
	seen := map[string]bool{}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				id := g.New("u")
				mu.Lock()
				if seen[id] {
					t.Errorf("duplicate %s", id)
				}
				seen[id] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
}

func decodeTime(u string) uint64 {
	var ms uint64
	for _, c := range u[:10] {
		ms = ms<<5 | uint64(strings.IndexRune(crockford, c))
	}
	return ms
}
