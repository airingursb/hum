package gitbridge_test

// Where cold backup bundles go by level (#148): key format, routing through
// store.LevelRouter to a level's own directory, and reading back keys from
// before levels. No PostgreSQL needed; Bundle itself is covered in
// bundle_pg_test.go.

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	gb "github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/store"
)

func TestBundleKeyFormat(t *testing.T) {
	day := time.Date(2026, 12, 19, 23, 30, 0, 0, time.FixedZone("x", -5*3600)) // 2026-12-20 UTC
	if got := gb.BundleKey(2, "kb", day); got != "backup/bundles/l2/kb/2026-12-20.bundle" {
		t.Fatalf("BundleKey %q", got)
	}
	if got := gb.LegacyBundleKey("kb", day); got != "backup/bundles/kb/2026-12-20.bundle" {
		t.Fatalf("LegacyBundleKey %q", got)
	}
	for _, tc := range []struct {
		key   string
		level core.Level
		ok    bool
		bad   bool
	}{
		{"backup/bundles/l0/kb/d.bundle", 0, true, false},
		{"backup/bundles/l2/kb/d.bundle", 2, true, false},
		{"backup/bundles/l32767/kb/x/d.bundle", 32767, true, false},
		{gb.BundleKey(1, "l2", day), 1, true, false},
		// From before levels, also for a repo named like a level segment.
		{"backup/bundles/kb/2026-12-20.bundle", 0, false, false},
		{gb.LegacyBundleKey("l2", day), 0, false, false},
		{"backup/x.bundle", 0, false, false},
		{"blobs/l2/aa/bb/x", 0, false, false},
		{"backup/bundles/lx/kb/d.bundle", 0, false, false},
		{"backup/bundles/l01/kb/d.bundle", 0, false, true},
		{"backup/bundles/l32768/kb/d.bundle", 0, false, true},
		{"backup/bundles/l1x/kb/d.bundle", 0, false, true},
	} {
		lvl, ok, err := gb.BundleKeyLevel(tc.key)
		if (err != nil) != tc.bad || ok != tc.ok || lvl != tc.level {
			t.Errorf("BundleKeyLevel(%q) = %d, %v, %v; want %d, %v, bad %v", tc.key, lvl, ok, err, tc.level, tc.ok, tc.bad)
		}
	}
}

// Bundle checks a key's level with BundleKeyLevel and then leaves the
// routing to store.LevelRouter, which reads the level with store.KeyLevel:
// the two must agree on every bundle key, or a bundle checked as level 2
// could land on the main backend.
func TestBundleKeyLevelMatchesRouter(t *testing.T) {
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	for _, key := range []string{
		gb.BundleKey(0, "kb", day),
		gb.BundleKey(2, "kb", day),
		gb.BundleKey(1, "l2", day),
		gb.LegacyBundleKey("kb", day),
		gb.LegacyBundleKey("l2", day),
		"backup/bundles/l32767/kb/x/d.bundle",
		"backup/bundles/l2/kb/",
		"backup/bundles/l2",
		"backup/bundles/l2/",
		"backup/bundles/lx/kb/d.bundle",
		"backup/bundles/lunch/a/b",
		"backup/bundles/l01/kb/d.bundle",
		"backup/bundles/l32768/kb/d.bundle",
		"backup/bundles/l1x/kb/d.bundle",
		"backup/bundles/l-1/kb/d.bundle",
	} {
		gl, gok, gerr := gb.BundleKeyLevel(key)
		sl, sok, serr := store.KeyLevel(key)
		if gl != sl || gok != sok || (gerr != nil) != (serr != nil) {
			t.Errorf("%q: gitbridge %d, %v, %v; store %d, %v, %v", key, gl, gok, gerr, sl, sok, serr)
		}
	}
}

// levelDirs is a router like humbundle's with HUM_LEVELS_FILE giving level
// 2 its own directory (and a prefix): main holds levels 0 and 1.
type levelDirs struct {
	main, l2 string
	router   *store.LevelRouter
}

func newLevelDirs(t *testing.T, prefix string) levelDirs {
	t.Helper()
	d := levelDirs{main: filepath.Join(t.TempDir(), "main"), l2: filepath.Join(t.TempDir(), "restricted")}
	lv := store.DefaultLevels()
	lv.Storage[2] = store.LevelStorage{Dir: d.l2, Prefix: prefix}
	r, err := store.OpenLevelRouter(lv, store.MainBackend{FSDir: d.main})
	if err != nil {
		t.Fatal(err)
	}
	d.router = r
	return d
}

func fileAt(t *testing.T, path string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

func readAll(t *testing.T, rc io.ReadCloser, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A level-2 key is read from level 2's directory, under its prefix; a level-1
// key from the main directory. Reading never falls back across levels.
func TestOpenBundleRoutesByLevel(t *testing.T) {
	ctx := context.Background()
	d := newLevelDirs(t, "restricted")
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	k1, k2 := gb.BundleKey(1, "kb", day), gb.BundleKey(2, "kb", day)
	mustWrite(t, filepath.Join(d.main, filepath.FromSlash(k1)), "one")
	mustWrite(t, filepath.Join(d.l2, "restricted", filepath.FromSlash(k2)), "two")

	rc, err := gb.OpenBundle(ctx, d.router, k1)
	if got := readAll(t, rc, err); got != "one" {
		t.Fatalf("level 1 bundle %q", got)
	}
	rc, err = gb.OpenBundle(ctx, d.router, k2)
	if got := readAll(t, rc, err); got != "two" {
		t.Fatalf("level 2 bundle %q", got)
	}
	rc, key, err := gb.OpenRepoBundle(ctx, d.router, 2, "kb", day)
	if got := readAll(t, rc, err); got != "two" || key != k2 {
		t.Fatalf("OpenRepoBundle level 2: %q from %s", got, key)
	}
	// The level-2 key is not looked up in the main directory: a copy there
	// (which should not exist) is not what OpenBundle returns.
	mustWrite(t, filepath.Join(d.main, filepath.FromSlash(k2)), "leaked")
	rc, err = gb.OpenBundle(ctx, d.router, k2)
	if got := readAll(t, rc, err); got != "two" {
		t.Fatalf("level 2 bundle read %q, want the level 2 directory's", got)
	}
	// A level the config does not have is an error, not the main backend.
	if _, err := gb.OpenBundle(ctx, d.router, gb.BundleKey(7, "kb", day)); !errors.Is(err, store.ErrUnknownLevel) {
		t.Fatalf("unknown level: %v, want ErrUnknownLevel", err)
	}
	if _, err := gb.OpenBundle(ctx, d.router, "backup/bundles/l01/kb/x.bundle"); err == nil {
		t.Fatal("bad level segment opened")
	}
}

// Bundles written before levels (backup/bundles/<repo>/<date>.bundle on the
// main backend) are still found: OpenRepoBundle tries the levelled key
// first, then the old one; OpenBundle reads the old key from main.
func TestOpenRepoBundleLegacyKey(t *testing.T) {
	ctx := context.Background()
	d := newLevelDirs(t, "")
	day := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for _, repo := range []string{"kb", "l2"} {
		legacy := gb.LegacyBundleKey(repo, day)
		mustWrite(t, filepath.Join(d.main, filepath.FromSlash(legacy)), "old "+repo)
		for _, level := range []core.Level{1, 2} {
			rc, key, err := gb.OpenRepoBundle(ctx, d.router, level, repo, day)
			if got := readAll(t, rc, err); got != "old "+repo || key != legacy {
				t.Fatalf("%s level %d: %q from %s, want the old key", repo, level, got, key)
			}
		}
		rc, err := gb.OpenBundle(ctx, d.router, legacy)
		if got := readAll(t, rc, err); got != "old "+repo {
			t.Fatalf("OpenBundle(%s) = %q", legacy, got)
		}
	}
	// The levelled key wins over the old one.
	mustWrite(t, filepath.Join(d.l2, filepath.FromSlash(gb.BundleKey(2, "kb", day))), "new")
	rc, key, err := gb.OpenRepoBundle(ctx, d.router, 2, "kb", day)
	if got := readAll(t, rc, err); got != "new" || key != gb.BundleKey(2, "kb", day) {
		t.Fatalf("levelled and old key: %q from %s", got, key)
	}
	if _, _, err := gb.OpenRepoBundle(ctx, d.router, 1, "none", day); !errors.Is(err, gb.ErrBundleNotFound) {
		t.Fatalf("missing bundle: %v", err)
	}
	// A plain store (no router) reads the levelled key from itself.
	fs, err := store.NewFSStore(d.l2)
	if err != nil {
		t.Fatal(err)
	}
	rc, key, err = gb.OpenRepoBundle(ctx, fs, 2, "kb", day)
	if got := readAll(t, rc, err); got != "new" || !strings.HasPrefix(key, "backup/bundles/l2/") {
		t.Fatalf("plain store: %q from %s", got, key)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
