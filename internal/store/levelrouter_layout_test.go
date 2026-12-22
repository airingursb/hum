package store

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// OpenLevelRouter warns (and still opens) when levels share a bucket or
// directory, or a level of a HUM_LEVELS_FILE has no storage: block; one
// slog Warn line per warning, the same text in Warnings.
func TestOpenLevelRouterWarnings(t *testing.T) {
	s3 := &S3Config{Endpoint: "http://127.0.0.1:1", Bucket: "hum-main", AccessKeyID: "a", SecretKey: "s"}
	fsDir := t.TempDir()
	restricted := t.TempDir()
	cases := []struct {
		name string
		lv   Levels
		mb   MainBackend
		want []string // substrings, one per warning, in order
	}{
		{"default levels: v0.1 layout, no warning", DefaultLevels(), MainBackend{S3: s3}, nil},
		{"default levels on fs", DefaultLevels(), MainBackend{FSDir: fsDir}, nil},
		{"own bucket each", threeLevels(map[core.Level]LevelStorage{
			0: {Bucket: "hum-l0"}, 1: {Bucket: "hum-l1"}, 2: {Bucket: "hum-l2"},
		}), MainBackend{S3: s3}, nil},
		{"two levels one bucket", threeLevels(map[core.Level]LevelStorage{
			0: {Bucket: "hum-l0"}, 1: {Bucket: "hum-shared", Prefix: "one"}, 2: {Bucket: "hum-shared", Prefix: "two"},
		}), MainBackend{S3: s3}, []string{"levels 1, 2 share bucket hum-shared"}},
		{"only one level in the main bucket", threeLevels(map[core.Level]LevelStorage{
			0: {Bucket: "hum-l0"}, 1: {Bucket: "hum-l1"}, 2: {Bucket: "hum-main", Prefix: "r"},
		}), MainBackend{S3: s3}, nil},
		{"sse only, rest bare", threeLevels(map[core.Level]LevelStorage{2: {SSE: SSES3}}), MainBackend{S3: s3}, []string{
			"levels 0, 1, 2 share main bucket hum-main",
			"levels 0, 1 have no storage: block in HUM_LEVELS_FILE: new objects of these levels go to the main bucket hum-main",
		}},
		{"restricted in own bucket, rest bare", threeLevels(map[core.Level]LevelStorage{2: {Bucket: "hum-l2"}}), MainBackend{S3: s3},
			[]string{"levels 0, 1 have no storage: block"}},
		{"file without any storage", Levels{
			Config:  core.LevelConfig{Levels: []core.LevelDef{{ID: 0, Name: "a"}, {ID: 1, Name: "b"}}},
			Storage: map[core.Level]LevelStorage{},
		}, MainBackend{S3: s3}, []string{"levels 0, 1 have no storage: block"}},
		{"fs prefix shares the main dir", threeLevels(map[core.Level]LevelStorage{0: {Prefix: "pub"}, 2: {Dir: restricted}}), MainBackend{FSDir: fsDir}, []string{
			"levels 0, 1 share main directory " + fsDir,
			"level 1 has no storage: block",
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			mb := c.mb
			mb.Logger = slog.New(slog.NewTextHandler(&buf, nil))
			r, err := OpenLevelRouter(c.lv, mb)
			if err != nil {
				t.Fatal(err)
			}
			got := r.Warnings()
			if len(got) != len(c.want) {
				t.Fatalf("Warnings = %q, want %d matching %q", got, len(c.want), c.want)
			}
			for i, w := range c.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("warning %d = %q, want it to mention %q", i, got[i], w)
				}
			}
			var lines []string
			if s := strings.TrimSpace(buf.String()); s != "" {
				lines = strings.Split(s, "\n")
			}
			if len(lines) != len(got) {
				t.Fatalf("logged %d lines, want %d:\n%s", len(lines), len(got), buf.String())
			}
			for _, l := range lines {
				if !strings.Contains(l, "level=WARN") {
					t.Errorf("log line %q is not a warning", l)
				}
			}
		})
	}
}

// newLevelRouter (not exported; OpenLevelRouter is the way in) runs the
// same directory check as OpenLevelRouter on the FSStores it is given.
func TestNewLevelRouterRefusesOverlappingDirs(t *testing.T) {
	base := t.TempDir()
	mk := func(d string) *FSStore {
		t.Helper()
		fs, err := NewFSStore(d)
		if err != nil {
			t.Fatal(err)
		}
		return fs
	}
	mainFS := mk(filepath.Join(base, "main"))
	cases := []struct {
		name   string
		routes map[core.Level]LevelRoute
	}{
		{"inside main", map[core.Level]LevelRoute{2: {Store: mk(filepath.Join(base, "main", "l2"))}}},
		{"same as main, other store", map[core.Level]LevelRoute{2: {Store: mk(filepath.Join(base, "main"))}}},
		{"two levels nested", map[core.Level]LevelRoute{
			0: {Store: mk(filepath.Join(base, "l0"))},
			2: {Store: mk(filepath.Join(base, "l0", "l2"))},
		}},
	}
	for _, c := range cases {
		_, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, c.routes)
		if err == nil || !strings.Contains(err.Error(), "same directory or nested") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// Symlinked into the main directory: still refused.
	if err := os.MkdirAll(filepath.Join(base, "main", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(base, "main", "sub"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, map[core.Level]LevelRoute{2: {Store: mk(link)}}); err == nil {
		t.Error("symlink into the main directory accepted")
	}
	// Disjoint directories, and the main store reused by a prefix route,
	// are fine.
	if _, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, map[core.Level]LevelRoute{
		0: {Prefix: "pub"},
		2: {Store: mk(filepath.Join(base, "l2"))},
	}); err != nil {
		t.Fatal(err)
	}
}
