package client

import (
	"crypto/rand"
	"encoding/binary"
	"time"
)

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewULID returns a new ULID (26 characters, Crockford base32: 48-bit
// millisecond time then 80 random bits). The CLI uses one as the
// Idempotency-Key of a write made outside an agent session (9.6).
func NewULID() string {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(time.Now().UnixMilli())<<16)
	if _, err := rand.Read(b[6:]); err != nil {
		panic("hum: crypto/rand failed: " + err.Error())
	}
	return encodeULID(b)
}

// encodeULID writes 128 bits as 26 base32 digits, most significant first;
// the first digit carries only the top 3 bits.
func encodeULID(b [16]byte) string {
	hi := binary.BigEndian.Uint64(b[:8])
	lo := binary.BigEndian.Uint64(b[8:])
	var out [26]byte
	for i := 25; i >= 0; i-- {
		out[i] = crockford[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out[:])
}
