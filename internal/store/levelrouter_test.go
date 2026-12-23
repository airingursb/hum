package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

var testSign = []byte("0123456789abcdef0123456789abcdef")

// newFSRouter opens a LevelRouter on an FS main backend with signing and
// serves its Handler under /_objects/.
func newFSRouter(t *testing.T, lv Levels, mainDir string) (*LevelRouter, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	r, err := OpenLevelRouter(lv, MainBackend{FSDir: mainDir, FSSign: &SignConfig{BaseURL: srv.URL + "/_objects/", Secret: testSign}})
	if err != nil {
		t.Fatal(err)
	}
	if h := r.Handler(); h != nil {
		mux.Handle("/_objects/", http.StripPrefix("/_objects", h))
	}
	return r, srv
}

func randHash() core.Hash {
	var h core.Hash
	_, _ = rand.Read(h[:])
	return h
}

func fileBytes(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func noFile(t *testing.T, name string) {
	t.Helper()
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists (or stat failed: %v)", name, err)
	}
}

// Without HUM_LEVELS_FILE the router is the main store: it passes the
// object store contract and writes the same files as a bare FSStore.
func TestLevelRouterDefaultIsMainStore(t *testing.T) {
	dir := t.TempDir()
	r, _ := newFSRouter(t, DefaultLevels(), dir)
	objectStoreContract(t, r, httpFetch(t))

	ctx := context.Background()
	bare, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := randHash()
	keys := []string{
		BlobKey(0, h, false), BlobKey(1, h, true), BlobKey(2, h, false),
		StagingKey("d_1", "u_1"), StagingLevelKey(1, "d_1", "u_2"), StagingLevelKey(2, "d_1", "u_3"),
		"readyz/probe", "backup/2026-12-19/x",
	}
	for _, k := range keys {
		if err := r.Put(ctx, k, 2, strings.NewReader("hi")); err != nil {
			t.Fatalf("Put %s: %v", k, err)
		}
		if err := bare.Put(ctx, k, 2, strings.NewReader("hi")); err != nil {
			t.Fatal(err)
		}
		if got := fileBytes(t, filepath.Join(dir, filepath.FromSlash(k))); string(got) != "hi" {
			t.Fatalf("%s: router wrote %q", k, got)
		}
		if st, k2, err := r.Route(k); err != nil || st != r.main.store || k2 != k {
			t.Fatalf("Route(%s) = %v, %s, %v", k, st, k2, err)
		}
	}
	if err := r.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.EnsureBuckets(ctx); err != nil {
		t.Fatal(err)
	}
}

func threeLevels(storage map[core.Level]LevelStorage) Levels {
	return Levels{Config: core.DefaultLevelConfig(), Storage: storage}
}

func TestLevelRouterFSDirs(t *testing.T) {
	ctx := context.Background()
	mainDir, restricted := t.TempDir(), t.TempDir()
	r, _ := newFSRouter(t, threeLevels(map[core.Level]LevelStorage{
		0: {Prefix: "pub"},
		2: {Dir: restricted},
	}), mainDir)

	h := randHash()
	put := func(k, body string) {
		t.Helper()
		if err := r.Put(ctx, k, int64(len(body)), strings.NewReader(body)); err != nil {
			t.Fatalf("Put %s: %v", k, err)
		}
	}
	put(BlobKey(0, h, false), "zero")
	put(BlobKey(1, h, false), "one")
	put(BlobKey(2, h, false), "two")
	put(StagingLevelKey(2, "d_1", "u_1"), "staged two")
	put(StagingKey("d_1", "u_0"), "legacy")

	f := func(root, k string) string { return filepath.Join(root, filepath.FromSlash(k)) }
	if got := fileBytes(t, f(mainDir, "pub/"+BlobKey(0, h, false))); string(got) != "zero" {
		t.Fatalf("l0 = %q", got)
	}
	noFile(t, f(mainDir, BlobKey(0, h, false)))
	if got := fileBytes(t, f(mainDir, BlobKey(1, h, false))); string(got) != "one" {
		t.Fatalf("l1 = %q", got)
	}
	if got := fileBytes(t, f(restricted, BlobKey(2, h, false))); string(got) != "two" {
		t.Fatalf("l2 = %q", got)
	}
	if got := fileBytes(t, f(restricted, StagingLevelKey(2, "d_1", "u_1"))); string(got) != "staged two" {
		t.Fatalf("staging l2 = %q", got)
	}
	noFile(t, f(mainDir, BlobKey(2, h, false)))
	noFile(t, f(mainDir, StagingLevelKey(2, "d_1", "u_1")))
	if got := fileBytes(t, f(mainDir, StagingKey("d_1", "u_0"))); string(got) != "legacy" {
		t.Fatalf("legacy staging = %q", got)
	}

	// Reads, ranges, Exists and Delete go to the same place.
	if got := mustRead(t)(r.Get(ctx, BlobKey(2, h, false))); string(got) != "two" {
		t.Fatalf("Get l2 = %q", got)
	}
	if got := mustRead(t)(r.GetRange(ctx, BlobKey(0, h, false), 1, 2)); string(got) != "er" {
		t.Fatalf("GetRange l0 = %q", got)
	}
	if ok, err := r.Exists(ctx, BlobKey(2, h, false)); !ok || err != nil {
		t.Fatalf("Exists l2 = %v, %v", ok, err)
	}
	if err := r.Delete(ctx, BlobKey(2, h, false)); err != nil {
		t.Fatal(err)
	}
	noFile(t, f(restricted, BlobKey(2, h, false)))
	if ok, _ := r.Exists(ctx, BlobKey(2, h, false)); ok {
		t.Fatal("deleted l2 object still exists")
	}
	if err := r.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestLevelRouterUnknownLevel(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, _ := newFSRouter(t, DefaultLevels(), dir) // levels 0..2
	h := randHash()
	for _, k := range []string{BlobKey(3, h, false), StagingLevelKey(7, "d_1", "u_1"), BundleLevelKey(3, "edge", "x.bundle")} {
		if err := r.Put(ctx, k, 1, strings.NewReader("x")); !errors.Is(err, ErrUnknownLevel) {
			t.Fatalf("Put %s: %v", k, err)
		}
		if _, err := r.Get(ctx, k); !errors.Is(err, ErrUnknownLevel) {
			t.Fatalf("Get %s: %v", k, err)
		}
		if _, err := r.GetRange(ctx, k, 0, 1); !errors.Is(err, ErrUnknownLevel) {
			t.Fatalf("GetRange %s: %v", k, err)
		}
		if _, err := r.Exists(ctx, k); !errors.Is(err, ErrUnknownLevel) {
			t.Fatalf("Exists %s: %v", k, err)
		}
		if err := r.Delete(ctx, k); !errors.Is(err, ErrUnknownLevel) {
			t.Fatalf("Delete %s: %v", k, err)
		}
		if _, err := r.SignGet(ctx, k, core.DownloadURLLifetime); !errors.Is(err, ErrUnknownLevel) {
			t.Fatalf("SignGet %s: %v", k, err)
		}
		if err := r.Copy(ctx, BlobKey(1, h, false), k); !errors.Is(err, ErrUnknownLevel) {
			t.Fatalf("Copy to %s: %v", k, err)
		}
		if err := r.Copy(ctx, k, BlobKey(1, h, false)); !errors.Is(err, ErrUnknownLevel) {
			t.Fatalf("Copy from %s: %v", k, err)
		}
		noFile(t, filepath.Join(dir, filepath.FromSlash(k)))
	}
	// Malformed level segments are bad keys, not the main backend.
	for _, k := range []string{"blobs/aa/bb/x", "blobs/l01/aa/x", "blobs/l-1/aa/x", "blobs/l99999/aa/x", "blobs/lx/aa", "staging/l02/d/u"} {
		if err := r.Put(ctx, k, 1, strings.NewReader("x")); !errors.Is(err, ErrBadKey) {
			t.Errorf("Put %s: %v", k, err)
		}
	}
	// A route for a level the config does not have is refused.
	if _, err := newLevelRouter(core.DefaultLevelConfig(), r.main.store, map[core.Level]LevelRoute{5: {Prefix: "x"}}); !errors.Is(err, ErrUnknownLevel) {
		t.Fatalf("route for level 5: %v", err)
	}
	if _, err := OpenLevelRouter(threeLevels(map[core.Level]LevelStorage{4: {Prefix: "x"}}), MainBackend{FSDir: dir}); !errors.Is(err, ErrUnknownLevel) {
		t.Fatalf("storage for level 4: %v", err)
	}
}

func TestKeyLevel(t *testing.T) {
	cases := []struct {
		key  string
		lvl  core.Level
		ok   bool
		bad  bool
		desc string
	}{
		{"blobs/l0/aa/bb/x", 0, true, false, "blob l0"},
		{"blobs/l12/aa/bb/x", 12, true, false, "blob l12"},
		{"blobs/l32767/x", 32767, true, false, "largest int16"},
		{"staging/l2/d_1/u_1", 2, true, false, "staging"},
		{"staging/l2", 2, true, false, "staging, level only"},
		{"staging/d_1/u_1", 0, false, false, "legacy staging"},
		{"staging/lunch/u", 0, false, false, "staging, not a level"},
		{"readyz/probe", 0, false, false, "other"},
		{"blobsx/l1/a", 0, false, false, "other root"},
		{"blobs", 0, false, false, "bare root"},
		{"blobs/aa/bb/x", 0, false, true, "blob without level"},
		{"blobs/l/x", 0, false, true, "empty level"},
		{"blobs/l01/x", 0, false, true, "leading zero"},
		{"blobs/l32768/x", 0, false, true, "too large"},
		{"blobs/l1x/x", 0, false, true, "trailing junk"},
		{"staging/l1x/d", 0, false, true, "staging trailing junk"},
		{"backup/bundles/l2/edge/2026-12-20.bundle", 2, true, false, "bundle l2"},
		{"backup/bundles/l0/edge/x/y", 0, true, false, "bundle l0, deeper"},
		{"backup/bundles/l2/2026-12-20.bundle", 0, false, false, "legacy bundle of repo l2"},
		{"backup/bundles/edge/2026-12-20.bundle", 0, false, false, "legacy bundle"},
		{"backup/bundles/l2", 0, false, false, "bundles, level segment only"},
		{"backup/bundles/lunch/a/b", 0, false, false, "bundle of repo lunch"},
		{"backup/bundles/l01/edge/x", 0, false, true, "bundle leading zero"},
		{"backup/bundles/l32768/edge/x", 0, false, true, "bundle too large"},
		{"backup/bundles/l1x/edge/x", 0, false, true, "bundle trailing junk"},
		{"backup/l2/edge/x", 0, false, false, "backup, not bundles"},
		{"backups/bundles/l2/edge/x", 0, false, false, "backups/ root"},
	}
	for _, c := range cases {
		lvl, ok, err := KeyLevel(c.key)
		if c.bad != errors.Is(err, ErrBadKey) || (!c.bad && err != nil) || lvl != c.lvl || ok != c.ok {
			t.Errorf("%s: KeyLevel(%q) = %d, %v, %v", c.desc, c.key, lvl, ok, err)
		}
	}
	if got := StagingLevelKey(2, "d_1", "u_2"); got != "staging/l2/d_1/u_2" {
		t.Fatalf("StagingLevelKey = %s", got)
	}
	if got := BundleLevelKey(2, "edge", "2026-12-20.bundle"); got != "backup/bundles/l2/edge/2026-12-20.bundle" {
		t.Fatalf("BundleLevelKey = %s", got)
	}
}

// Cold-backup bundles at a level go where that level's blobs go; bundles
// from before levels, including those of a repo named "l2", stay on the
// main backend.
func TestLevelRouterBundleKeys(t *testing.T) {
	ctx := context.Background()
	mainDir, restricted := t.TempDir(), t.TempDir()
	r, _ := newFSRouter(t, threeLevels(map[core.Level]LevelStorage{
		0: {Prefix: "pub"},
		2: {Dir: restricted},
	}), mainDir)
	f := func(root, k string) string { return filepath.Join(root, filepath.FromSlash(k)) }
	put := func(k, body string) {
		t.Helper()
		if err := r.Put(ctx, k, int64(len(body)), strings.NewReader(body)); err != nil {
			t.Fatalf("Put %s: %v", k, err)
		}
	}

	b2 := BundleLevelKey(2, "edge", "2026-12-20.bundle")
	b0 := BundleLevelKey(0, "edge", "2026-12-20.bundle")
	b1 := BundleLevelKey(1, "edge", "2026-12-20.bundle")
	legacyL2 := "backup/bundles/l2/2026-12-20.bundle" // repo named l2, pre-level key
	legacy := "backup/bundles/edge/2026-12-19.bundle"
	put(b2, "two")
	put(b0, "zero")
	put(b1, "one")
	put(legacyL2, "legacy l2 repo")
	put(legacy, "legacy")

	if got := fileBytes(t, f(restricted, b2)); string(got) != "two" {
		t.Fatalf("l2 bundle = %q", got)
	}
	noFile(t, f(mainDir, b2))
	if got := fileBytes(t, f(mainDir, "pub/"+b0)); string(got) != "zero" {
		t.Fatalf("l0 bundle = %q", got)
	}
	noFile(t, f(mainDir, b0))
	if got := fileBytes(t, f(mainDir, b1)); string(got) != "one" {
		t.Fatalf("l1 bundle = %q", got)
	}
	if got := fileBytes(t, f(mainDir, legacyL2)); string(got) != "legacy l2 repo" {
		t.Fatalf("legacy bundle of repo l2 = %q", got)
	}
	noFile(t, f(restricted, legacyL2))
	if got := fileBytes(t, f(mainDir, legacy)); string(got) != "legacy" {
		t.Fatalf("legacy bundle = %q", got)
	}

	// Route names the backend and key callers used to build by hand.
	if st, k, err := r.Route(b2); err != nil || st == r.main.store || k != b2 {
		t.Fatalf("Route(%s) = %v, %s, %v", b2, st, k, err)
	}
	if st, k, err := r.Route(b0); err != nil || st != r.main.store || k != "pub/"+b0 {
		t.Fatalf("Route(%s) = %v, %s, %v", b0, st, k, err)
	}
	for _, k := range []string{legacyL2, legacy, "backup/bundles/l2"} {
		if st, k2, err := r.Route(k); err != nil || st != r.main.store || k2 != k {
			t.Fatalf("Route(%s) = %v, %s, %v", k, st, k2, err)
		}
	}

	// Reads, signed URLs, Exists, Copy and Delete follow the same route.
	if got := mustRead(t)(r.Get(ctx, b2)); string(got) != "two" {
		t.Fatalf("Get l2 bundle = %q", got)
	}
	if got := mustRead(t)(r.GetRange(ctx, b0, 1, 2)); string(got) != "er" {
		t.Fatalf("GetRange l0 bundle = %q", got)
	}
	if ok, err := r.Exists(ctx, b2); !ok || err != nil {
		t.Fatalf("Exists l2 bundle = %v, %v", ok, err)
	}
	u, err := r.SignGet(ctx, b2, core.DownloadURLLifetime)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u, "/@l2/") {
		t.Fatalf("SignGet l2 bundle = %s, want the level dir's URL segment", u)
	}
	if code, body := httpFetch(t)(u); code != http.StatusOK || string(body) != "two" {
		t.Fatalf("GET signed l2 bundle = %d %q", code, body)
	}
	copied := BundleLevelKey(2, "edge", "copy.bundle")
	if err := r.Copy(ctx, legacy, copied); err != nil {
		t.Fatal(err)
	}
	if got := fileBytes(t, f(restricted, copied)); string(got) != "legacy" {
		t.Fatalf("legacy -> l2 bundle copy = %q", got)
	}
	noFile(t, f(mainDir, copied))
	if err := r.Delete(ctx, b2); err != nil {
		t.Fatal(err)
	}
	noFile(t, f(restricted, b2))
	if got := fileBytes(t, f(mainDir, legacyL2)); string(got) != "legacy l2 repo" {
		t.Fatal("deleting the l2 bundle touched the legacy bundle of repo l2")
	}

	// A malformed level segment followed by two segments is a bad key, not
	// a legacy bundle on the main backend.
	if err := r.Put(ctx, "backup/bundles/l02/edge/x.bundle", 1, strings.NewReader("x")); !errors.Is(err, ErrBadKey) {
		t.Fatalf("Put with level l02: %v", err)
	}
	noFile(t, f(mainDir, "backup/bundles/l02/edge/x.bundle"))
}

func TestLevelRouterCopyFS(t *testing.T) {
	ctx := context.Background()
	mainDir, restricted := t.TempDir(), t.TempDir()
	r, _ := newFSRouter(t, threeLevels(map[core.Level]LevelStorage{
		0: {Prefix: "pub"},
		2: {Dir: restricted},
	}), mainDir)

	big := make([]byte, 3<<20+5)
	_, _ = rand.Read(big)
	h := randHash()
	src := StagingLevelKey(1, "d_1", "u_1")
	if err := r.Put(ctx, src, int64(len(big)), bytes.NewReader(big)); err != nil {
		t.Fatal(err)
	}

	// Main -> other directory: streamed, same bytes and length.
	dst2 := BlobKey(2, h, false)
	if err := r.Copy(ctx, src, dst2); err != nil {
		t.Fatal(err)
	}
	got := fileBytes(t, filepath.Join(restricted, filepath.FromSlash(dst2)))
	if len(got) != len(big) || !bytes.Equal(got, big) {
		t.Fatalf("l1 -> l2 copy: %d bytes, want %d", len(got), len(big))
	}
	// Other directory -> main under a prefix (reclassify down).
	dst0 := BlobKey(0, h, false)
	if err := r.Copy(ctx, dst2, dst0); err != nil {
		t.Fatal(err)
	}
	if got := fileBytes(t, filepath.Join(mainDir, "pub", filepath.FromSlash(dst0))); !bytes.Equal(got, big) {
		t.Fatal("l2 -> l0 copy differs")
	}
	// Same backend, different prefixes: the backend's own Copy.
	dst1 := BlobKey(1, h, false)
	if err := r.Copy(ctx, dst0, dst1); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t)(r.Get(ctx, dst1)); !bytes.Equal(got, big) {
		t.Fatal("l0 -> l1 copy differs")
	}
	// Same level, same directory.
	if err := r.Copy(ctx, dst2, StagingLevelKey(2, "d_2", "u_2")); err != nil {
		t.Fatal(err)
	}

	// Missing source: ErrNotFound, nothing written, both across and within.
	missing := StagingLevelKey(1, "d_1", "u_missing")
	other := BlobKey(2, randHash(), false)
	if err := r.Copy(ctx, missing, other); !errors.Is(err, ErrNotFound) {
		t.Fatalf("copy of a missing source across backends: %v", err)
	}
	if ok, _ := r.Exists(ctx, other); ok {
		t.Fatal("copy of a missing source left an object")
	}
	if err := r.Copy(ctx, missing, BlobKey(1, randHash(), false)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("copy of a missing source in one backend: %v", err)
	}
	// Empty object across backends.
	empty := StagingLevelKey(1, "d_1", "u_empty")
	if err := r.Put(ctx, empty, 0, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	if err := r.Copy(ctx, empty, other); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t)(r.Get(ctx, other)); len(got) != 0 {
		t.Fatalf("empty copy = %q", got)
	}
}

// lyingStore reports a size that does not match the body it gives.
type lyingStore struct {
	core.ObjectStore
	body string
	size int64
}

func (l lyingStore) GetSized(context.Context, string) (io.ReadCloser, int64, error) {
	return io.NopCloser(strings.NewReader(l.body)), l.size, nil
}

// plainStore hides GetSized.
type plainStore struct{ core.ObjectStore }

func TestLevelRouterCopyChecksLength(t *testing.T) {
	ctx := context.Background()
	mainFS, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		body string
		size int64
	}{{"short", 10}, {"much too long", 4}} {
		r, err := newLevelRouter(core.DefaultLevelConfig(), lyingStore{ObjectStore: mainFS, body: c.body, size: c.size},
			map[core.Level]LevelRoute{2: {Store: other}})
		if err != nil {
			t.Fatal(err)
		}
		dst := BlobKey(2, randHash(), false)
		if err := r.Copy(ctx, StagingLevelKey(1, "d", "u"), dst); !errors.Is(err, ErrSizeMismatch) {
			t.Fatalf("body %q as %d bytes: %v", c.body, c.size, err)
		}
		if ok, _ := other.Exists(ctx, dst); ok {
			t.Fatal("object left after a length mismatch")
		}
	}
	// A source that cannot report sizes is refused instead of buffered.
	r, err := newLevelRouter(core.DefaultLevelConfig(), plainStore{mainFS}, map[core.Level]LevelRoute{2: {Store: other}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Copy(ctx, StagingLevelKey(1, "d", "u"), BlobKey(2, randHash(), false)); err == nil || !strings.Contains(err.Error(), "sizes") {
		t.Fatalf("copy from a store without GetSized: %v", err)
	}
}

func TestLevelRouterFSSignedURLs(t *testing.T) {
	ctx := context.Background()
	mainDir, restricted := t.TempDir(), t.TempDir()
	r, srv := newFSRouter(t, threeLevels(map[core.Level]LevelStorage{2: {Dir: restricted}}), mainDir)
	fetch := httpFetch(t)
	h := randHash()
	k1, k2 := BlobKey(1, h, false), BlobKey(2, h, false)
	_ = r.Put(ctx, k1, 3, strings.NewReader("one"))
	_ = r.Put(ctx, k2, 3, strings.NewReader("two"))

	u1, err := r.SignGet(ctx, k1, core.DownloadURLLifetime)
	if err != nil {
		t.Fatal(err)
	}
	u2, err := r.SignGet(ctx, k2, core.DownloadURLLifetime)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u1, srv.URL+"/_objects/blobs/") || !strings.HasPrefix(u2, srv.URL+"/_objects/@l2/blobs/") {
		t.Fatalf("URLs %s, %s", u1, u2)
	}
	if st, b := fetch(u1); st != 200 || string(b) != "one" {
		t.Fatalf("GET l1 = %d %q", st, b)
	}
	if st, b := fetch(u2); st != 200 || string(b) != "two" {
		t.Fatalf("GET l2 = %d %q", st, b)
	}
	// A URL signed for one directory does not open the other.
	if st, _ := fetch(strings.Replace(u2, "/@l2/", "/", 1)); st != http.StatusForbidden {
		t.Fatalf("l2 URL on the main directory = %d", st)
	}
	if st, _ := fetch(strings.Replace(u1, "/_objects/", "/_objects/@l2/", 1)); st != http.StatusForbidden {
		t.Fatalf("l1 URL on the l2 directory = %d", st)
	}
	if st, _ := fetch(strings.Replace(u2, "/@l2/", "/@l9/", 1)); st != http.StatusNotFound {
		t.Fatalf("unknown segment = %d", st)
	}
}

func TestOpenLevelRouterBackendMismatch(t *testing.T) {
	s3 := &S3Config{Endpoint: "http://127.0.0.1:1", Bucket: "b", AccessKeyID: "a", SecretKey: "s"}
	cases := []struct {
		name string
		mb   MainBackend
		st   LevelStorage
		want string
	}{
		{"dir on s3", MainBackend{S3: s3}, LevelStorage{Dir: "/x"}, "FS main"},
		{"bucket on fs", MainBackend{FSDir: t.TempDir()}, LevelStorage{Bucket: "x"}, "S3 main"},
		{"sse on fs", MainBackend{FSDir: t.TempDir()}, LevelStorage{SSE: SSES3}, "S3 main"},
	}
	for _, c := range cases {
		_, err := OpenLevelRouter(threeLevels(map[core.Level]LevelStorage{2: c.st}), c.mb)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if _, err := OpenLevelRouter(DefaultLevels(), MainBackend{}); err == nil {
		t.Error("no main backend accepted")
	}
	if _, err := OpenLevelRouter(DefaultLevels(), MainBackend{S3: s3, FSDir: t.TempDir()}); err == nil {
		t.Error("two main backends accepted")
	}
}

func TestS3StoreSSEConfig(t *testing.T) {
	base := S3Config{Endpoint: "http://127.0.0.1:1", Bucket: "b", AccessKeyID: "a", SecretKey: "s"}
	for _, c := range []struct {
		sse, kms string
		ok       bool
	}{{"", "", true}, {SSES3, "", true}, {SSEKMS, "", true}, {SSEKMS, "k", true}, {"aes", "", false}, {SSES3, "k", false}, {"", "k", false}} {
		cfg := base
		cfg.SSE, cfg.SSEKMSKeyID = c.sse, c.kms
		if _, err := NewS3Store(cfg); (err == nil) != c.ok {
			t.Errorf("SSE %q KMS %q: %v", c.sse, c.kms, err)
		}
	}
}

// S3: a level in another bucket with SSE-KMS, a level in the main bucket
// with SSE-S3, and the main level without SSE, all on one fake endpoint.
func TestLevelRouterS3(t *testing.T) {
	ctx := context.Background()
	f, srv := newFakeS3(t)
	f.addBucket("hum-restricted")
	mainCfg := S3Config{Endpoint: srv.URL, Bucket: f.bucket, AccessKeyID: f.creds.accessKey, SecretKey: f.creds.secretKey, Now: f.now}
	lv := threeLevels(map[core.Level]LevelStorage{
		0: {SSE: SSES3},
		2: {Bucket: "hum-restricted", SSE: SSEKMS, KMSKeyID: "key-1", Prefix: "r"},
	})
	r, err := OpenLevelRouter(lv, MainBackend{S3: &mainCfg})
	if err != nil {
		t.Fatal(err)
	}
	if r.Handler() != nil {
		t.Fatal("S3-only router has an FS handler")
	}
	if len(r.stores) != 3 {
		t.Fatalf("%d backends, want 3", len(r.stores))
	}
	h := randHash()
	src := StagingLevelKey(1, "d_1", "u_1")
	if err := r.Put(ctx, src, 5, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	if err := r.Put(ctx, BlobKey(0, h, false), 4, strings.NewReader("zero")); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if f.sse["hum-test/"+src] != "" || f.sse["hum-test/"+BlobKey(0, h, false)] != SSES3 {
		t.Errorf("SSE on writes = %v", f.sse)
	}
	f.mu.Unlock()

	// Across buckets on one endpoint: server-side copy with the target's SSE.
	dst := BlobKey(2, h, false)
	before := f.copies
	if err := r.Copy(ctx, src, dst); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if f.copies != before+1 {
		t.Errorf("copies %d -> %d, want a server-side copy", before, f.copies)
	}
	if got := string(f.extra["hum-restricted"]["r/"+dst]); got != "hello" {
		t.Errorf("restricted bucket has %q", got)
	}
	if _, ok := f.objects[dst]; ok {
		t.Error("l2 object in the main bucket")
	}
	if got := f.sse["hum-restricted/r/"+dst]; got != SSEKMS+"|key-1" {
		t.Errorf("SSE of copied object = %q", got)
	}
	f.mu.Unlock()
	// Same bucket, different SSE: still server-side, SSE of the target.
	dst0 := BlobKey(0, randHash(), false)
	if err := r.Copy(ctx, src, dst0); err != nil {
		t.Fatal(err)
	}
	// Inside one store (src.store == dst.store): the store's own Copy,
	// which still sends that store's SSE headers.
	dst2b := StagingLevelKey(2, "d_2", "u_2")
	dst1 := BlobKey(1, randHash(), false)
	before = f.copies
	if err := r.Copy(ctx, dst, dst2b); err != nil {
		t.Fatal(err)
	}
	if err := r.Copy(ctx, src, dst1); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if f.copies != before+2 {
		t.Errorf("copies %d -> %d, want two server-side copies", before, f.copies)
	}
	for k, want := range map[string]string{
		"hum-test/" + dst0:          SSES3,
		"hum-restricted/r/" + dst2b: SSEKMS + "|key-1",
		"hum-test/" + dst1:          "",
	} {
		if got, ok := f.sse[k]; !ok || got != want {
			t.Errorf("SSE of %s = %q (written %v), want %q", k, got, ok, want)
		}
	}
	if got := string(f.extra["hum-restricted"]["r/"+dst2b]); got != "hello" {
		t.Errorf("same-store copy in the restricted bucket has %q", got)
	}
	f.mu.Unlock()
	// One HTTP client for every bucket of the endpoint.
	for _, s := range r.stores[1:] {
		if s.(*S3Store).client != r.stores[0].(*S3Store).client {
			t.Fatal("S3 stores of one endpoint do not share an HTTP client")
		}
	}
	if got := mustRead(t)(r.Get(ctx, dst)); string(got) != "hello" {
		t.Fatalf("Get l2 = %q", got)
	}
	if err := r.Copy(ctx, StagingLevelKey(1, "d_1", "u_none"), BlobKey(2, randHash(), false)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("copy of missing source: %v", err)
	}
	u, err := r.SignGet(ctx, dst, core.DownloadURLLifetime)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u, "/hum-restricted/r/blobs/l2/") {
		t.Fatalf("signed URL %s", u)
	}
	if st, b := httpFetch(t)(u); st != 200 || string(b) != "hello" {
		t.Fatalf("GET signed l2 = %d %q", st, b)
	}

	if err := r.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	delete(f.extra, "hum-restricted")
	f.mu.Unlock()
	err = r.Ping(ctx)
	if err == nil {
		t.Fatal("Ping with a missing level bucket succeeded")
	}
	if msg := err.Error(); !strings.Contains(msg, "bucket hum-restricted (level 2)") || strings.Contains(msg, "hum-test") {
		t.Fatalf("Ping error %q should name the restricted bucket and level only", msg)
	}

	// A client passed in S3Config.Client is the one every bucket uses.
	own := &http.Client{}
	mainCfg.Client = own
	r2, err := OpenLevelRouter(lv, MainBackend{S3: &mainCfg})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range r2.stores {
		if s.(*S3Store).client != own {
			t.Fatal("S3Config.Client not used for every bucket")
		}
	}
}

// Copy between an S3 backend and an FS backend (no shared server) streams
// both ways, using the S3 Content-Length as the size.
func TestLevelRouterCopyS3FS(t *testing.T) {
	ctx := context.Background()
	f, srv := newFakeS3(t)
	s3 := newFakeS3Store(t, f, srv)
	fs, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := newLevelRouter(core.DefaultLevelConfig(), fs, map[core.Level]LevelRoute{2: {Store: s3}})
	if err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 1<<20+3)
	_, _ = rand.Read(big)
	h := randHash()
	src := StagingLevelKey(1, "d", "u")
	if err := r.Put(ctx, src, int64(len(big)), bytes.NewReader(big)); err != nil {
		t.Fatal(err)
	}
	before := f.copies
	if err := r.Copy(ctx, src, BlobKey(2, h, false)); err != nil {
		t.Fatal(err)
	}
	if f.copies != before {
		t.Fatal("FS -> S3 used CopyObject")
	}
	f.mu.Lock()
	ok := bytes.Equal(f.objects[BlobKey(2, h, false)], big)
	f.mu.Unlock()
	if !ok {
		t.Fatal("FS -> S3 copy differs")
	}
	if err := r.Copy(ctx, BlobKey(2, h, false), BlobKey(1, h, false)); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t)(fs.Get(ctx, BlobKey(1, h, false))); !bytes.Equal(got, big) {
		t.Fatal("S3 -> FS copy differs")
	}
	if err := r.Copy(ctx, BlobKey(2, randHash(), false), BlobKey(1, randHash(), false)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("S3 -> FS missing source: %v", err)
	}
}

// Level dirs may not be the main directory, inside it, around it, or
// overlap each other, also through symlinks or unclean paths; the outer
// directory's handler would serve the inner level's files with the outer
// secret.
func TestOpenLevelRouterFSDirOverlap(t *testing.T) {
	root := t.TempDir()
	mainDir := filepath.Join(root, "main")
	if err := os.MkdirAll(filepath.Join(mainDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "other")
	linkToMainSub := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(mainDir, "sub"), linkToMainSub); err != nil {
		t.Fatal(err)
	}
	linkToMain := filepath.Join(root, "mainlink")
	if err := os.Symlink(mainDir, linkToMain); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		mainDir string
		st      map[core.Level]LevelStorage
	}{
		{"same as main", mainDir, map[core.Level]LevelStorage{2: {Dir: mainDir}}},
		{"same as main, unclean", mainDir, map[core.Level]LevelStorage{2: {Dir: mainDir + "/x/../"}}},
		{"inside main", mainDir, map[core.Level]LevelStorage{2: {Dir: filepath.Join(mainDir, "restricted")}}},
		{"inside main as its URL segment", mainDir, map[core.Level]LevelStorage{2: {Dir: filepath.Join(mainDir, "@l2")}}},
		{"around main", mainDir, map[core.Level]LevelStorage{2: {Dir: root}}},
		{"root dir", mainDir, map[core.Level]LevelStorage{2: {Dir: "/"}}},
		{"symlink into main", mainDir, map[core.Level]LevelStorage{2: {Dir: linkToMainSub}}},
		{"missing dir under a symlink into main", mainDir, map[core.Level]LevelStorage{2: {Dir: filepath.Join(linkToMainSub, "new", "l2")}}},
		{"main through a symlink", linkToMain, map[core.Level]LevelStorage{2: {Dir: filepath.Join(mainDir, "r")}}},
		{"two levels, same dir", mainDir, map[core.Level]LevelStorage{1: {Dir: other}, 2: {Dir: other}}},
		{"two levels, nested", mainDir, map[core.Level]LevelStorage{1: {Dir: other}, 2: {Dir: filepath.Join(other, "l2")}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := OpenLevelRouter(threeLevels(c.st), MainBackend{FSDir: c.mainDir, FSSign: &SignConfig{BaseURL: "http://x/_objects", Secret: testSign}})
			if err == nil || !strings.Contains(err.Error(), "nested") {
				t.Fatalf("accepted (or other error): %v", err)
			}
		})
	}
	// Refused before any level directory is created.
	noFile(t, filepath.Join(mainDir, "restricted"))
	noFile(t, filepath.Join(mainDir, "@l2"))
	noFile(t, filepath.Join(mainDir, "sub", "new"))
	noFile(t, other)

	// Siblings, including ones whose names extend the other's, are fine.
	r, err := OpenLevelRouter(threeLevels(map[core.Level]LevelStorage{
		1: {Dir: mainDir + "-l1"},
		2: {Dir: filepath.Join(root, "mai")},
	}), MainBackend{FSDir: mainDir})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.stores) != 3 {
		t.Fatalf("%d backends, want 3", len(r.stores))
	}
}

// Requests that try to reach the restricted directory through the main
// handler, a path trick or the wrong secret get 403 or 404 and none of its
// content: on the handler directly, and through a server mux that cleans
// paths (its redirects carry no content).
func TestLevelRouterFSSignedURLBypass(t *testing.T) {
	ctx := context.Background()
	mainDir, restricted := t.TempDir(), t.TempDir()
	r, srv := newFSRouter(t, threeLevels(map[core.Level]LevelStorage{2: {Dir: restricted}}), mainDir)
	const secret = "TOP-SECRET-L2"
	k2 := BlobKey(2, randHash(), false)
	if err := r.Put(ctx, k2, int64(len(secret)), strings.NewReader(secret)); err != nil {
		t.Fatal(err)
	}
	u2, err := r.SignGet(ctx, k2, core.DownloadURLLifetime)
	if err != nil {
		t.Fatal(err)
	}
	if st, b := httpFetch(t)(u2); st != http.StatusOK || string(b) != secret {
		t.Fatalf("legit l2 URL = %d %q", st, b)
	}
	_, rawQ, _ := strings.Cut(u2, "?")
	q, err := url.ParseQuery(rawQ)
	if err != nil {
		t.Fatal(err)
	}
	l2q, exp := "?"+rawQ, q.Get("exp")
	mainFS := r.fs[""]
	// mainQ signs key with the main directory's secret.
	mainQ := func(key string) string { return "?exp=" + exp + "&sig=" + mainFS.mac(key, exp) }
	ek := escapeKey(k2)

	paths := []string{
		// The segment percent-encoded: the main handler sees key "@l2/...".
		"/%40l2/" + ek + l2q,
		"/%40l2/" + ek + mainQ("@l2/"+k2),
		// A doubled slash before the segment.
		"//@l2/" + ek + l2q,
		"//@l2/" + ek + mainQ("@l2/"+k2),
		"//@l2/" + ek + mainQ("/@l2/"+k2),
		// Dot segments out of the level segment, plain and encoded.
		"/@l2/../" + ek + l2q,
		"/@l2/../" + ek + mainQ(k2),
		"/@l2/%2e%2e/" + ek + l2q,
		"/@l2/%2e%2e/" + ek + mainQ(k2),
		"/@l2/%2E%2E/" + ek + mainQ("../"+k2),
		"/@l2/./" + ek + mainQ(k2),
		// The slash after the segment encoded.
		"/@l2%2f" + ek + l2q,
		"/@l2%2f" + ek + mainQ("@l2/"+k2),
		"/@l2%2F" + ek + mainQ(k2),
		// The right path, signed with the main secret.
		"/@l2/" + ek + mainQ(k2),
		"/@l2/" + ek + mainQ("@l2/"+k2),
		// The main path with the l2 signature.
		"/" + ek + l2q,
	}
	// The client does not follow redirects: following the mux's redirect of
	// "//@l2/<key>" with the l2 signature would just be the legit URL.
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	h := r.Handler()
	for _, p := range paths {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://hum.test"+p, nil))
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
			t.Errorf("handler %s = %d", p, rec.Code)
		}
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("handler %s returned the restricted content", p)
		}

		resp, err := noRedirect.Get(srv.URL + "/_objects" + p)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusNotFound:
		case resp.StatusCode >= 300 && resp.StatusCode < 400:
			// The mux's own redirect to the cleaned path (301 on older Go,
			// 307 on newer): no content, and the cleaned target is a
			// request of its own. Following it must not give the
			// restricted content either, unless the request already
			// carried the level 2 signature (then the target is just the
			// legit URL).
			loc := resp.Header.Get("Location")
			if strings.Contains(loc, "..") || strings.Contains(loc, "//@") {
				t.Errorf("server %s redirects to %s", p, loc)
			}
			target, err := resp.Request.URL.Parse(loc)
			if err != nil {
				t.Errorf("server %s redirects to unparsable %q: %v", p, loc, err)
				break
			}
			tr, err := noRedirect.Get(target.String())
			if err != nil {
				t.Fatal(err)
			}
			tb, _ := io.ReadAll(tr.Body)
			tr.Body.Close()
			if strings.Contains(string(tb), secret) && !strings.HasSuffix(p, l2q) {
				t.Errorf("server %s redirects to %s, which returns the restricted content", p, loc)
			}
		default:
			t.Errorf("server %s = %d", p, resp.StatusCode)
		}
		if strings.Contains(string(b), secret) {
			t.Errorf("server %s returned the restricted content", p)
		}
	}
}

// pingStore is a backend whose Ping runs f.
type pingStore struct {
	core.ObjectStore
	f func(context.Context) error
}

func (p *pingStore) Ping(ctx context.Context) error { return p.f(ctx) }

// Ping probes the backends at the same time and names the failing one.
func TestLevelRouterPingConcurrentAndNamed(t *testing.T) {
	fs, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Each Ping waits until all three have started: probed one after the
	// other, the first would wait until the deadline.
	var started sync.WaitGroup
	started.Add(3)
	all := make(chan struct{})
	go func() { started.Wait(); close(all) }()
	wait := func(fail error) func(context.Context) error {
		var once sync.Once
		return func(ctx context.Context) error {
			once.Do(started.Done)
			select {
			case <-all:
				return fail
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	mainS := &pingStore{fs, wait(nil)}
	l0 := &pingStore{fs, wait(nil)}
	l2 := &pingStore{fs, wait(errors.New("disk gone"))}
	r, err := newLevelRouter(core.DefaultLevelConfig(), mainS, map[core.Level]LevelRoute{0: {Store: l0}, 2: {Store: l2}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = r.Ping(ctx)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ping = %v, want the level 2 error before the deadline", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "(level 2)") || !strings.Contains(msg, "disk gone") || strings.Contains(msg, "level 0") || strings.Contains(msg, "main") {
		t.Fatalf("Ping error %q should name level 2 only", msg)
	}
}
