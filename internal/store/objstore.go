package store

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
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

var (
	_ core.ObjectStore = (*FSStore)(nil)
	_ SizedGetter      = (*FSStore)(nil)
)

// SizedGetter is an object store that can say how long an object is when
// opening it. LevelRouter needs it on the source of a Copy between two
// backends, to stream the object into Put without holding it in memory.
type SizedGetter interface {
	GetSized(ctx context.Context, key string) (body io.ReadCloser, size int64, err error)
}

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

// StagingKey is the key uploads had before levels were enforced:
// staging/{draft_id}/{upload_id}. LevelRouter sends such keys to the main
// backend. New uploads use StagingLevelKey.
func StagingKey(draftID, uploadID string) string {
	return "staging/" + draftID + "/" + uploadID
}

// StagingLevelKey is where an upload waits before it is attached to a path
// (7.3, 13.4): staging/l{level}/{draft_id}/{upload_id}, level being the
// highest level in the draft's scope (see core.ObjectStore).
func StagingLevelKey(level core.Level, draftID, uploadID string) string {
	return fmt.Sprintf("staging/l%d/%s/%s", level, draftID, uploadID)
}

// bundlesRoot is where the git bundles of the cold backup go (#148):
// backup/bundles/<repo>/<file> before levels, BundleLevelKey after.
const bundlesRoot = "backup/bundles/"

// BundleLevelKey is where a cold-backup git bundle of a repo whose content
// reaches level goes: backup/bundles/l{level}/{repo}/{file}. LevelRouter
// sends it to that level's backend like a blob. repo and file must each be
// one non-empty key segment; the router only reads the level segment when
// at least two segments follow it, so the key stays apart from the
// pre-level backup/bundles/{repo}/{file} even for a repo named "l2".
func BundleLevelKey(level core.Level, repo, file string) string {
	return fmt.Sprintf("%sl%d/%s/%s", bundlesRoot, level, repo, file)
}

// KeyLevel reads the level segment of a key: blobs/l{n}/...,
// staging/l{n}/... and backup/bundles/l{n}/A/B... (at least two segments
// after the level) give (n, true, nil). Other keys give ok = false,
// including staging keys written before levels (staging/{draft_id}/...)
// and bundles written before levels (backup/bundles/{repo}/{file}, also
// when the repo is named like a level, as in backup/bundles/l2/x.bundle).
// A blobs/ key without a level segment, or a level segment that is not a
// plain non-negative decimal int16 (l01, l-1, l99999), is ErrBadKey.
func KeyLevel(key string) (level core.Level, ok bool, err error) {
	if rest, found := strings.CutPrefix(key, bundlesRoot); found {
		seg, tail, _ := strings.Cut(rest, "/")
		if !strings.Contains(tail, "/") || !looksLikeLevel(seg) {
			return 0, false, nil // backup/bundles/{repo}/{file}
		}
		return parseLevelSeg(key, seg)
	}
	root, rest, found := strings.Cut(key, "/")
	if !found || (root != "blobs" && root != "staging") {
		return 0, false, nil
	}
	seg, _, _ := strings.Cut(rest, "/")
	if !looksLikeLevel(seg) {
		if root == "blobs" {
			return 0, false, fmt.Errorf("%w: %q has no level segment", ErrBadKey, key)
		}
		return 0, false, nil // staging/{draft_id}/...: draft ids start with "d_"
	}
	return parseLevelSeg(key, seg)
}

// looksLikeLevel: seg is "l" and a digit, then anything; parseLevelSeg
// decides whether it is a well-formed level.
func looksLikeLevel(seg string) bool {
	return len(seg) >= 2 && seg[0] == 'l' && seg[1] >= '0' && seg[1] <= '9'
}

func parseLevelSeg(key, seg string) (core.Level, bool, error) {
	n, perr := strconv.ParseUint(seg[1:], 10, 15)
	if perr != nil || (len(seg) > 2 && seg[1] == '0') {
		return 0, false, fmt.Errorf("%w: %q has a bad level segment", ErrBadKey, key)
	}
	return core.Level(n), true, nil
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
