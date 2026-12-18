package store

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// Object storage errors shared by FSStore and S3Store.
var (
	// ErrNotFound: Get, GetRange or Copy named a key with no object.
	ErrNotFound = errors.New("store: object not found")
	// ErrBadKey: the key is not a clean relative path (see ValidKey).
	ErrBadKey = errors.New("store: invalid object key")
	// ErrSizeMismatch: Put read a different number of bytes than size.
	ErrSizeMismatch = errors.New("store: object size mismatch")
	// ErrSignUnsupported: SignGet on a store that has no way to serve
	// signed URLs (an FSStore without SignConfig).
	ErrSignUnsupported = errors.New("store: signed URLs not configured")
)

// MaxSignTTL is the longest SignGet lifetime S3 accepts (7 days). hum signs
// for core.DownloadURLLifetime (5 minutes).
const MaxSignTTL = 7 * 24 * time.Hour

var _ core.ObjectStore = (*FSStore)(nil)

// BlobKey is where archived content lives (6.5, core.ObjectStore):
// blobs/l{level}/{hex[0:2]}/{hex[2:4]}/{hex}, plus ".zst" when compressed.
func BlobKey(level int16, sum core.Hash, zstd bool) string {
	h := hex.EncodeToString(sum[:])
	k := fmt.Sprintf("blobs/l%d/%s/%s/%s", level, h[0:2], h[2:4], h)
	if zstd {
		k += ".zst"
	}
	return k
}

// StagingKey is where an upload waits before it is attached to a path (7.3):
// staging/{draft_id}/{upload_id}.
func StagingKey(draftID, uploadID string) string {
	return "staging/" + draftID + "/" + uploadID
}

// ValidKey reports whether key is usable by both stores: a non-empty,
// clean, relative slash path (no "..", no empty or "." segments, no
// backslash, no control characters), at most 1024 bytes (the S3 limit).
func ValidKey(key string) bool {
	if key == "" || len(key) > 1024 || strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") {
		return false
	}
	if path.Clean(key) != key || key == "." || key == ".." || strings.HasPrefix(key, "../") {
		return false
	}
	for _, r := range key {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return false
		}
	}
	return true
}

func checkKey(key string) error {
	if !ValidKey(key) {
		return fmt.Errorf("%w: %q", ErrBadKey, key)
	}
	return nil
}

// checkRange validates GetRange arguments; both stores read
// [offset, min(offset+length, size)) and return an empty body when offset is
// at or past the end.
func checkRange(offset, length int64) error {
	if offset < 0 || length < 0 {
		return fmt.Errorf("store: invalid range offset=%d length=%d", offset, length)
	}
	return nil
}

type emptyBody struct{}

func (emptyBody) Read([]byte) (int, error) { return 0, io.EOF }
func (emptyBody) Close() error             { return nil }

// escapeKey URI-encodes a slash path, keeping "/".
func escapeKey(p string) string { return uriEncode(p, false) }

// uriEncode keeps A-Z a-z 0-9 - . _ ~ (and "/" unless encodeSlash) and
// percent-encodes every other byte in upper-case hex.
func uriEncode(s string, encodeSlash bool) string {
	const hexd = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9',
			c == '-', c == '.', c == '_', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexd[c>>4])
			b.WriteByte(hexd[c&15])
		}
	}
	return b.String()
}
