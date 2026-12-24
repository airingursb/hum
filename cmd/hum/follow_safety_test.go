package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// Review fixes of hum follow: links resolved through the links of main,
// repeated 410s, parents swapped for links, names one file system folds
// together, skipped files, temporary names, download limits and the check
// after a diff.

// newFollower is a follower on fx's directory and state, outside a run.
func newFollower(t *testing.T, fx *followFixture) (*follower, *bytes.Buffer) {
	t.Helper()
	var stderr bytes.Buffer
	a := &app{stdout: &bytes.Buffer{}, stderr: &stderr, getenv: func(string) string { return "" },
		sleepFn: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}
	c := client.New(fx.srv.URL, clienttest.Key)
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	if err := os.MkdirAll(filepath.Dir(fx.state), 0o700); err != nil {
		t.Fatal(err)
	}
	f := &follower{a: a, c: c, prefix: kb, dir: fx.dir, statePath: fx.state, wait: 1, once: true,
		token: randHex(), sizes: map[string]int64{}, skipped: map[string]string{}}
	if err := f.load(c.Server); err != nil {
		t.Fatal(err)
	}
	return f, &stderr
}

func TestResolvesInside(t *testing.T) {
	links := map[string]string{
		"d/x":    "..",      // d/.. is the root: inside
		"d/up2":  "../..",   // outside
		"loop/a": "b",       // a -> b -> a
		"loop/b": "a",       //
		"abs":    "/etc",    // absolute
		"s/sib":  "../d/x",  // through d/x to the root
		"deep/l": "../d/x/", // the root, with a trailing slash
	}
	lookup := func(p string) (string, bool, error) { t, ok := links[p]; return t, ok, nil }
	for _, tc := range []struct {
		rel, target string
		inside      bool
	}{
		{"a.md", "b.md", true},
		{"sub/a.md", "../b.md", true},
		{"sub/a.md", "../../b.md", false},
		{"a.md", "..", false},
		{"a.md", ".", true},
		{"a.md", "", false},
		{"a.md", "/etc/passwd", false},
		{"l", "d/x", true},          // the root itself
		{"l", "d/x/..", false},      // the review's chain: d/x -> .. then ..
		{"l", "d/x/../etc", false},  //
		{"l", "d/x/d/x/a.md", true}, // round the root and back
		{"l", "d/up2", false},       // a link that itself leaves
		{"l", "d/up2/hum/kb/a.md", false},
		{"l", "loop/a", false},          // a loop
		{"l", "abs", false},             // through an absolute link
		{"l", "s/sib/..", false},        // two links deep, then up
		{"l", "deep/l/a.md", true},      //
		{"sub/l", "../d/x/sub/a", true}, //
	} {
		got, err := resolvesInside(tc.rel, tc.target, lookup)
		if err != nil || got != tc.inside {
			t.Errorf("%s -> %q: inside %v, want %v (%v)", tc.rel, tc.target, got, tc.inside, err)
		}
	}
}

// TestFollowRefusesLinkChainOutside is the review's case: d/x -> .. is
// inside (the root) and l -> d/x/.. reads as d, but resolves to the
// parent of the directory. Neither in one tree nor across two merges, in
// either order, does such a link get placed.
func TestFollowRefusesLinkChainOutside(t *testing.T) {
	sym := func(paths ...string) map[string]string {
		m := map[string]string{}
		for _, p := range paths {
			m[p] = "symlink"
		}
		return m
	}
	t.Run("one tree", func(t *testing.T) {
		fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n", kb + "d/f.md": "f\n"})
		fx.srv.Commit(map[string]*string{kb + "d/x": clienttest.Str(".."), kb + "l": clienttest.Str("d/x/..")},
			sym(kb+"d/x", kb+"l"))
		r := fx.once(t)
		if r.code == 0 || !strings.Contains(r.stdout, "resolves outside") || !strings.Contains(r.stdout, `l is a link to \"d/x/..\"`) {
			t.Fatalf("exit %d %s", r.code, r.stdout)
		}
		for _, rel := range []string{"l", "d/x", "a.md"} {
			if _, err := os.Lstat(filepath.Join(fx.dir, rel)); err == nil {
				t.Errorf("%s placed although the tree was refused", rel)
			}
		}
	})
	t.Run("link to the link later", func(t *testing.T) {
		fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n", kb + "d/f.md": "f\n"})
		fx.srv.Commit(map[string]*string{kb + "d/x": clienttest.Str("..")}, sym(kb+"d/x"))
		fx.mustOnce(t) // d/x -> .. alone is the root: placed
		if target, err := os.Readlink(filepath.Join(fx.dir, "d", "x")); err != nil || target != ".." {
			t.Fatalf("d/x -> %q %v", target, err)
		}
		fx.srv.Commit(map[string]*string{kb + "l": clienttest.Str("d/x/..")}, sym(kb+"l"))
		r := fx.once(t)
		if r.code == 0 || !strings.Contains(r.stdout, "resolves outside") {
			t.Fatalf("exit %d %s", r.code, r.stdout)
		}
		if _, err := os.Lstat(filepath.Join(fx.dir, "l")); err == nil {
			t.Error("l placed")
		}
	})
	t.Run("directory becomes the link later", func(t *testing.T) {
		fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n", kb + "d/x/f.md": "f\n"})
		fx.srv.Commit(map[string]*string{kb + "l": clienttest.Str("d/x/..")}, sym(kb+"l"))
		fx.mustOnce(t) // l -> d/x/.. is d while d/x is a directory
		fx.srv.Commit(map[string]*string{kb + "d/x/f.md": nil, kb + "d/x": clienttest.Str("..")}, sym(kb+"d/x"))
		r := fx.once(t)
		if r.code == 0 || !strings.Contains(r.stdout, "resolves outside") {
			t.Fatalf("exit %d %s", r.code, r.stdout)
		}
		if fi, err := os.Lstat(filepath.Join(fx.dir, "d", "x")); err != nil || !fi.IsDir() {
			t.Errorf("d/x changed although the tree was refused: %v %v", fi, err)
		}
	})
	t.Run("live diff", func(t *testing.T) {
		fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n", kb + "d/f.md": "f\n"})
		fx.srv.Commit(map[string]*string{kb + "d/x": clienttest.Str("..")}, sym(kb+"d/x"))
		fx.mustOnce(t)
		f, _ := newFollower(t, fx)
		fx.srv.Commit(map[string]*string{kb + "l": clienttest.Str("d/x/..")}, sym(kb+"l"))
		err := f.update(context.Background())
		if err == nil || !strings.Contains(err.Error(), "resolves outside") {
			t.Fatalf("update: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(fx.dir, "l")); err == nil {
			t.Error("l placed")
		}
	})
	t.Run("links with .. that stay inside", func(t *testing.T) {
		fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n", kb + "sub/b.md": "b\n"})
		fx.srv.Commit(map[string]*string{kb + "sub/up": clienttest.Str("../a.md"), kb + "sub/dir": clienttest.Str(".."),
			kb + "via": clienttest.Str("sub/dir/sub/b.md")}, sym(kb+"sub/up", kb+"sub/dir", kb+"via"))
		fx.mustOnce(t)
		if followReadLocal(t, fx.dir, "via") != "b\n" || followReadLocal(t, fx.dir, "sub/up") != "a\n" {
			t.Error("links inside not placed")
		}
	})
}

// TestFollowDrainOnceRepeated410 stops instead of looping when GET /events
// keeps answering 410 for the cursor it restarts from.
func TestFollowDrainOnceRepeated410(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	f, _ := newFollower(t, fx)
	f.st.Cursor = 5
	gone := clienttest.Failure{Status: 410, Code: clienttest.CursorExpired}
	fx.srv.Fail("GET /events", gone, gone, gone, gone, gone, gone, gone, gone)
	err := f.drainOnce(context.Background())
	if err == nil || !strings.Contains(err.Error(), "twice in a row") {
		t.Fatalf("drainOnce: %v", err)
	}
	calls := 0
	for _, r := range fx.srv.Requests() {
		if r.Path == "/events" {
			calls++
		}
	}
	if calls > 3 {
		t.Errorf("%d GET /events before giving up", calls)
	}
}

// TestFollowParentSwappedForLink: a directory of dir replaced by a link to
// a directory outside is never removed or read through.
func TestFollowParentSwappedForLink(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	fx.mustOnce(t)
	host := filepath.Join(t.TempDir(), "host")
	if err := os.MkdirAll(filepath.Join(host, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"b.md", "same-as-a.md", "deep/c.md"} {
		if err := os.WriteFile(filepath.Join(host, filepath.FromSlash(rel)), []byte("host file\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sub := filepath.Join(fx.dir, "sub")
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(host, sub); err != nil {
		t.Fatal(err)
	}
	hostIntact := func() {
		t.Helper()
		for _, rel := range []string{"b.md", "same-as-a.md", "deep/c.md"} {
			if b, err := os.ReadFile(filepath.Join(host, filepath.FromSlash(rel))); err != nil || string(b) != "host file\n" {
				t.Errorf("host %s: %q %v", rel, b, err)
			}
		}
	}

	seq := fx.srv.Commit(map[string]*string{kb + "sub/b.md": nil, kb + "sub/deep/c.md": clienttest.Str("charlie 2\n")}, nil)

	// the diff: removing sub/b.md stops
	f, _ := newFollower(t, fx)
	err := f.update(context.Background())
	if err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Fatalf("update: %v", err)
	}
	hostIntact()

	// the removal itself, had the link appeared after the read
	f, _ = newFollower(t, fx)
	local := map[string]localEntry{"sub/b.md": {typ: "file", mode: "file", blob: clienttest.Blob("bravo\n"), perm: 0o444}}
	final := map[string]followFile{}
	err = f.apply(context.Background(), seq, final, map[string]followFile{}, []string{"sub/b.md"}, local)
	if err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Fatalf("apply: %v", err)
	}
	hostIntact()

	// the full check: the link is in the way and hum did not write it
	r := fx.once(t)
	if r.code == 0 || !strings.Contains(r.stdout, "did not write") {
		t.Fatalf("full check: exit %d %s", r.code, r.stdout)
	}
	hostIntact()
}

// TestFollowNameCollisions: paths that are one name on a case- or
// normalization-insensitive file system stop the run before any write.
func TestFollowNameCollisions(t *testing.T) {
	pairs := nameCollisions(map[string]followFile{
		"Docs/a.md": {},
		"docs/b.md": {},
		"café.md":   {},
		"café.md":  {},
		"README.md": {},
		"readme.MD": {},
		"x/y.md":    {},
	})
	// in byte order of the later path's first sighting
	want := [][2]string{{"café.md", "café.md"}, {"Docs", "docs"}, {"README.md", "readme.MD"}}
	if !reflect.DeepEqual(pairs, want) {
		t.Errorf("collisions %q, want %q", pairs, want)
	}

	files := map[string]string{kb + "a.md": "a\n", kb + "Docs/x.md": "x\n", kb + "docs/y.md": "y\n"}

	// a file system that keeps them apart takes both
	fx := newFollowFixture(t, files)
	old := followNamesFold
	defer func() { followNamesFold = old }()
	followNamesFold = func(*follower) (bool, error) { return false, nil }
	fx.mustOnce(t)

	// one that folds them refuses, naming the pair, and writes nothing
	fx = newFollowFixture(t, files)
	followNamesFold = func(*follower) (bool, error) { return true, nil }
	r := fx.once(t)
	if r.code == 0 || !strings.Contains(r.stdout, string(apierr.CaseCollision)) || !strings.Contains(r.stdout, "Docs and docs") {
		t.Fatalf("exit %d %s", r.code, r.stdout)
	}
	if ents, _ := os.ReadDir(fx.dir); len(ents) != 0 {
		t.Errorf("wrote %v", ents)
	}

	// the probe leaves nothing behind
	followNamesFold = old
	fx = newFollowFixture(t, map[string]string{kb + "a.md": "a\n"})
	f, _ := newFollower(t, fx)
	if err := os.MkdirAll(fx.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.probeFolding(); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(fx.dir); len(ents) != 0 {
		t.Errorf("probe left %v", ents)
	}
}

// TestFollowSkipsPrunedFile: a file the server cannot give now is skipped
// and reported, the rest applied, and it is fetched at the next full
// check; no access to a file stops the run.
func TestFollowSkipsPrunedFile(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	fx.srv.FailFile(kb+"sub/b.md", apierr.VersionPruned)
	r := fx.once(t)
	if r.code != 0 {
		t.Fatalf("exit %d %s %s", r.code, r.stdout, r.stderr)
	}
	out := r.out(t)
	if !reflect.DeepEqual(out["skipped"], []any{"sub/b.md"}) || !strings.Contains(r.stderr, "sub/b.md skipped") {
		t.Errorf("summary %v\n%s", out, r.stderr)
	}
	if _, err := os.Lstat(filepath.Join(fx.dir, "sub", "b.md")); err == nil {
		t.Error("skipped file written")
	}
	if followReadLocal(t, fx.dir, "sub/deep/c.md") != "charlie\n" {
		t.Error("the rest not applied")
	}
	st := fx.readState(t)
	if _, ok := st.Files["sub/b.md"]; ok || st.Applied != 1 || st.TreeHash != expectedHash(kbFiles(), nil) {
		t.Errorf("state %+v", st)
	}

	fx.srv.FailFile(kb+"sub/b.md", "")
	n := len(fx.srv.Requests())
	out = fx.mustOnce(t)
	if paths, _ := followFetched(t, fx.srv, n); !reflect.DeepEqual(paths, []string{kb + "sub/b.md"}) {
		t.Errorf("next check fetched %v", paths)
	}
	if followReadLocal(t, fx.dir, "sub/b.md") != "bravo\n" || len(out["skipped"].([]any)) != 0 {
		t.Errorf("not fetched again: %v", out)
	}

	fx2 := newFollowFixture(t, kbFiles())
	fx2.srv.FailFile(kb+"sub/b.md", apierr.PathForbidden)
	r = fx2.once(t)
	if r.code == 0 || !strings.Contains(r.stdout, string(apierr.PathForbidden)) {
		t.Fatalf("forbidden: exit %d %s", r.code, r.stdout)
	}
}

// TestFollowKeepsTempLookalikes: a file of main named like a temporary
// file is not removed at start; only names with a recorded token are.
func TestFollowKeepsTempLookalikes(t *testing.T) {
	fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n", kb + ".hum-tmp-notes.md": "notes\n",
		kb + "sub/.hum-tmp-x": "x\n"})
	fx.mustOnce(t)
	n := len(fx.srv.Requests())
	fx.mustOnce(t)
	if paths, _ := followFetched(t, fx.srv, n); len(paths) != 0 {
		t.Errorf("second run fetched %v: files were removed at start", paths)
	}
	if followReadLocal(t, fx.dir, ".hum-tmp-notes.md") != "notes\n" || followReadLocal(t, fx.dir, "sub/.hum-tmp-x") != "x\n" {
		t.Error("lookalikes changed")
	}
}

// TestFollowPlaceLimit: place reads no more than the size of the listing.
func TestFollowPlaceLimit(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	f, _ := newFollower(t, fx)
	if err := os.MkdirAll(fx.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data := "0123456789"
	want := followFile{Type: "file", Mode: "file", Blob: clienttest.Blob(data)}
	err := f.place("x.bin", want, strings.NewReader(data+"more bytes than listed"), int64(len(data)))
	if err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("place: %v", err)
	}
	if ents, _ := os.ReadDir(fx.dir); len(ents) != 0 {
		t.Errorf("left %v", ents)
	}
	if err := f.place("x.bin", want, strings.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if followReadLocal(t, fx.dir, "x.bin") != data {
		t.Error("content")
	}
}

// TestFollowPeriodicVerify: a local edit the diffs do not touch is found
// and repaired by the full check every --verify-every.
func TestFollowPeriodicVerify(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	fx.mustOnce(t)
	n0 := len(fx.srv.Requests())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	var res result
	wg.Add(1)
	go func() {
		defer wg.Done()
		res = runCtx(t, ctx, fx.srv, fx.e, "", "follow", kb, fx.dir, "--state", fx.state, "--wait", "1", "--verify-every", "20ms")
	}()
	// Past the start's own full check, and between two checks: a full
	// check lists (GET /tree) and then reads dir, so an edit made after
	// its listing but before its read is repaired by that check, with no
	// listing after n. The follower makes one request at a time and only
	// waits on GET /events once a check is over, so when the last request
	// is such a wait no check is between its listing and its read, and the
	// repair below must come from a check that lists after n.
	var n int
	waitFor(t, func() bool {
		rs := fx.srv.Requests()
		listed := false
		for _, r := range rs[n0:] {
			listed = listed || r.Path == "/tree"
		}
		last := rs[len(rs)-1]
		n = len(rs)
		return listed && last.Path == "/events" && strings.Contains(last.Query, "wait=")
	})
	c := filepath.Join(fx.dir, "sub", "deep", "c.md")
	_ = os.Chmod(c, 0o644)
	if err := os.WriteFile(c, []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(c); err == nil && string(b) == "charlie\n" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	wg.Wait()
	if followReadLocal(t, fx.dir, "sub/deep/c.md") != "charlie\n" {
		t.Fatalf("not repaired: %s", res.stderr)
	}
	if !strings.Contains(res.stderr, "sub/deep/c.md was changed locally") {
		t.Errorf("no warning: %s", res.stderr)
	}
	trees := 0
	for _, r := range fx.srv.Requests()[n:] {
		if r.Path == "/tree" {
			trees++
		}
	}
	if trees == 0 {
		t.Error("repaired without a full listing")
	}
	if r := run(t, fx.srv, fx.e, "", "follow", kb, fx.dir, "--state", fx.state, "--verify-every", "-1s"); r.code != 2 {
		t.Errorf("negative --verify-every: exit %d", r.code)
	}
}
