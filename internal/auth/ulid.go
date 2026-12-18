package auth

import (
	"crypto/rand"
	"io"
	"time"
)

// crockford is the Crockford base32 alphabet used by ULIDs.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewULID returns a 26-char ULID: 48-bit Unix milliseconds followed by 80
// random bits, Crockford base32. Not monotonic within a millisecond; callers
// only need uniqueness and rough time order. r nil means crypto/rand.Reader.
//
// This is a small stand-in until core.IDs has an implementation.
func NewULID(t time.Time, r io.Reader) (string, error) {
	if r == nil {
		r = rand.Reader
	}
	var b [16]byte
	ms := uint64(t.UnixMilli())
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	if _, err := io.ReadFull(r, b[6:]); err != nil {
		return "", err
	}
	// 128 bits -> 26 chars of 5 bits; the first char carries the top 3 bits.
	var out [26]byte
	var acc uint64
	var bits uint
	idx := 0
	// Leading 2 padding bits so 128 bits fill 130 = 26*5.
	acc, bits = 0, 2
	for _, v := range b {
		acc = acc<<8 | uint64(v)
		bits += 8
		for bits >= 5 {
			bits -= 5
			out[idx] = crockford[(acc>>bits)&31]
			idx++
		}
	}
	return string(out[:]), nil
}

// NewKeyID returns "k_" + ULID (D4).
func NewKeyID(t time.Time, r io.Reader) (string, error) {
	u, err := NewULID(t, r)
	if err != nil {
		return "", err
	}
	return "k_" + u, nil
}

// ValidULID reports whether s is 26 Crockford base32 chars whose first char
// is at most '7' (the 128-bit range).
func ValidULID(s string) bool {
	if len(s) != 26 || s[0] > '7' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isCrockford(s[i]) {
			return false
		}
	}
	return true
}

func isCrockford(c byte) bool {
	for i := 0; i < len(crockford); i++ {
		if crockford[i] == c {
			return true
		}
	}
	return false
}
