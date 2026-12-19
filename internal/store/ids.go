package store

import (
	"crypto/rand"
	"io"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// crockford is the Crockford base32 alphabet ULIDs use.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// ULIDs implements core.IDs: "<prefix>_" + a 26-character ULID (48-bit Unix
// milliseconds, 80 random bits, Crockford base32). Within one millisecond the
// random part is incremented instead of redrawn, so IDs from one generator
// sort in the order they were made. It is safe for concurrent use.
type ULIDs struct {
	mu      sync.Mutex
	now     func() time.Time
	rand    io.Reader
	lastMS  uint64
	lastRnd [10]byte
}

var _ core.IDs = (*ULIDs)(nil)

// NewULIDs returns a generator; now nil means time.Now, r nil means
// crypto/rand.Reader.
func NewULIDs(now func() time.Time, r io.Reader) *ULIDs {
	if now == nil {
		now = time.Now
	}
	if r == nil {
		r = rand.Reader
	}
	return &ULIDs{now: now, rand: r}
}

// New returns prefix + "_" + ULID. It panics only if the random source fails,
// which crypto/rand does not.
func (g *ULIDs) New(prefix string) string {
	u, err := g.ULID()
	if err != nil {
		panic("store: ulid: " + err.Error())
	}
	return prefix + "_" + u
}

// ULID returns the next 26-character ULID.
func (g *ULIDs) ULID() (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ms := uint64(g.now().UnixMilli())
	if ms <= g.lastMS {
		// Same millisecond, or the clock stepped back: keep the last time and
		// add one to the random part so the order still holds.
		ms = g.lastMS
		if !increment(g.lastRnd[:]) {
			// 2^80 IDs in one millisecond: move to the next millisecond.
			ms++
			if _, err := io.ReadFull(g.rand, g.lastRnd[:]); err != nil {
				return "", err
			}
		}
	} else if _, err := io.ReadFull(g.rand, g.lastRnd[:]); err != nil {
		return "", err
	}
	g.lastMS = ms
	return encodeULID(ms, g.lastRnd), nil
}

// increment adds one to a big-endian number; false on overflow.
func increment(b []byte) bool {
	for i := len(b) - 1; i >= 0; i-- {
		b[i]++
		if b[i] != 0 {
			return true
		}
	}
	return false
}

func encodeULID(ms uint64, rnd [10]byte) string {
	var b [16]byte
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	copy(b[6:], rnd[:])
	// 128 bits plus 2 leading zero bits = 26 groups of 5 bits.
	var out [26]byte
	var acc uint64
	bits := uint(2)
	idx := 0
	for _, v := range b {
		acc = acc<<8 | uint64(v)
		bits += 8
		for bits >= 5 {
			bits -= 5
			out[idx] = crockford[(acc>>bits)&31]
			idx++
		}
	}
	return string(out[:])
}
