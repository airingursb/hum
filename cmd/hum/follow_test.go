package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/client/clienttest"
)

// Tests of hum follow against the fake (clienttest). follow_e2e_test.go
// runs the same flows against a real humd.

const kb = "/hum/kb/"

func kbFiles() map[string]string {
	return map[string]string{
		"/hum/kb/a.md":             "alpha\n",
		"/hum/kb/sub/b.md":         "bravo\n",
		"/hum/kb/sub/deep/c.md":    "charlie\n",
		"/hum/kb/sub/same-as-a.md": "alpha\n",
		"/hum/other.md":            "outside\n",
	}
}

type followFixture struct {
	srv   *clienttest.Server
	dir   string
	state string
	e     env
}

func newFollowFixture(t *testing.T, files map[string]string) *followFixture {
	t.Helper()
	srv := clienttest.New(files)
	t.Cleanup(srv.Close)
	base := t.TempDir()
	return &followFixture{srv: srv, dir: filepath.Join(base, "kb"), state: filepath.Join(base, "state", "kb.json"),
		e: env{"HOME": filepath.Join(base, "home")}}
}

func (fx *followFixture) once(t *testing.T, extra ...string) result {
	t.Helper()
	args := append([]string{"follow", kb, fx.dir, "--state", fx.state, "--once"}, extra...)
	return run(t, fx.srv, fx.e, "", args...)
}

func (fx *followFixture) mustOnce(t *testing.T) map[string]any {
	t.Helper()
	r := fx.once(t)
	if r.code != 0 {
		t.Fatalf("follow --once: exit %d\nstdout: %s\nstderr: %s", r.code, r.stdout, r.stderr)
	}
	return r.out(t)
}

func (fx *followFixture) readState(t *testing.T) followState {
	t.Helper()
	data, err := os.ReadFile(fx.state)
	if err != nil {
		t.Fatal(err)
	}
	var st followState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// followFetched returns the paths read through POST /files:batchGet in requests
// [from:], and the number of signed-URL downloads.
func followFetched(t *testing.T, srv *clienttest.Server, from int) (paths []string, downloads int) {
	t.Helper()
	for _, r := range srv.Requests()[from:] {
		switch {
		case r.Method == "POST" && r.Path == "/files:batchGet":
			var body struct {
				Hints *bool `json:"hints"`
				Files []struct {
					Path string `json:"path"`
				} `json:"files"`
			}
			if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
				t.Fatal(err)
			}
			if body.Hints == nil || *body.Hints {
				t.Errorf("batch read without hints=false: %s", r.Body)
			}
			for _, f := range body.Files {
				paths = append(paths, f.Path)
			}
		case strings.HasPrefix(r.Path, "/_objects/"):
			downloads++
		}
	}
	sort.Strings(paths)
	return paths, downloads
}

// expectedHash is the tree hash of files (absolute path -> content) under
// kb, computed from the server's view independently of the local walk.
func expectedHash(files map[string]string, modes map[string]string) string {
	m := map[string]followFile{}
	for p, c := range files {
		rel, ok := strings.CutPrefix(p, kb)
		if !ok {
			continue
		}
		mode := modes[p]
		if mode == "" {
			mode = "file"
		}
		typ := "file"
		if mode == "symlink" {
			typ = "symlink"
		}
		m[rel] = followFile{Type: typ, Mode: mode, Blob: clienttest.Blob(c)}
	}
	return followTreeHash(m)
}

func followReadLocal(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func perm(t *testing.T, dir, rel string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestFollowCheckout(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	files := kbFiles()
	files["/hum/kb/bin/run.sh"] = "#!/bin/sh\necho hi\n"
	files["/hum/kb/link.md"] = "sub/b.md"
	modes := map[string]string{"/hum/kb/bin/run.sh": "exec", "/hum/kb/link.md": "symlink"}
	seq := fx.srv.Commit(map[string]*string{"/hum/kb/bin/run.sh": clienttest.Str(files["/hum/kb/bin/run.sh"]),
		"/hum/kb/link.md": clienttest.Str("sub/b.md")}, modes)

	out := fx.mustOnce(t)
	if out["applied_seq"] != float64(seq) || out["event"] != "caught up" {
		t.Fatalf("summary: %v", out)
	}
	if want := expectedHash(files, modes); out["tree_hash"] != want {
		t.Fatalf("tree hash %v, want %s", out["tree_hash"], want)
	}
	for _, rel := range []string{"a.md", "sub/b.md", "sub/deep/c.md", "sub/same-as-a.md", "bin/run.sh"} {
		if got := followReadLocal(t, fx.dir, rel); got != files[kb+rel] {
			t.Errorf("%s = %q", rel, got)
		}
	}
	if p := perm(t, fx.dir, "a.md"); p != 0o444 {
		t.Errorf("a.md perm %o, want 444", p)
	}
	if p := perm(t, fx.dir, "bin/run.sh"); p != 0o555 {
		t.Errorf("run.sh perm %o, want 555", p)
	}
	if target, err := os.Readlink(filepath.Join(fx.dir, "link.md")); err != nil || target != "sub/b.md" {
		t.Errorf("link.md -> %q, %v", target, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(fx.dir), "other.md")); err == nil {
		t.Error("a file outside the prefix was written")
	}
	// alpha is fetched once for a.md and sub/same-as-a.md
	paths, _ := followFetched(t, fx.srv, 0)
	if len(paths) != 5 || out["downloaded"] != float64(5) || out["reused"] != float64(1) {
		t.Errorf("fetched %v, summary %v", paths, out)
	}
	st := fx.readState(t)
	if st.Applied != seq || st.Cursor != fx.srv.LastEventID() || len(st.Files) != 6 || st.Pending != nil {
		t.Errorf("state: %+v", st)
	}
	if inside(fx.dir, fx.state) {
		t.Error("state is inside the directory")
	}

	// a second run with nothing new downloads nothing
	n := len(fx.srv.Requests())
	out = fx.mustOnce(t)
	if paths, _ := followFetched(t, fx.srv, n); len(paths) != 0 || out["applied_seq"] != float64(seq) {
		t.Errorf("idle run fetched %v: %v", paths, out)
	}
}

func TestFollowDefaultStateOutsideDir(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	r := run(t, fx.srv, fx.e, "", "follow", kb, fx.dir, "--once")
	if r.code != 0 {
		t.Fatalf("exit %d: %s %s", r.code, r.stdout, r.stderr)
	}
	matches, _ := filepath.Glob(filepath.Join(fx.e["HOME"], ".hum", "follow", "*.json"))
	if len(matches) != 1 {
		t.Fatalf("state files: %v", matches)
	}
	ents, _ := os.ReadDir(fx.dir)
	names := []string{}
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if !reflect.DeepEqual(names, []string{"a.md", "sub"}) {
		t.Errorf("dir holds %v", names)
	}
	r = run(t, fx.srv, fx.e, "", "follow", kb, fx.dir, "--state", filepath.Join(fx.dir, "s.json"))
	if r.code != 2 || !strings.Contains(r.stdout, "inside") {
		t.Errorf("state inside dir: exit %d %s", r.code, r.stdout)
	}
}

func TestFollowRefusesForeignDirAndSecondProcess(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	if err := os.MkdirAll(fx.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.dir, "mine.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := fx.once(t)
	if r.code == 0 || !strings.Contains(r.stdout, "not empty") {
		t.Fatalf("non-empty dir: exit %d %s", r.code, r.stdout)
	}
	if followReadLocal(t, fx.dir, "mine.txt") != "x" {
		t.Fatal("user file touched")
	}

	fx2 := newFollowFixture(t, kbFiles())
	if err := os.MkdirAll(filepath.Dir(fx2.state), 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockFile(fx2.state + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	r = fx2.once(t)
	unlock()
	if r.code == 0 || !strings.Contains(r.stdout, "another hum follow") {
		t.Fatalf("second process: exit %d %s", r.code, r.stdout)
	}
	fx2.mustOnce(t) // and with the lock released it works
}

// TestFollowLiveUpdate follows main and checks that a merge under the
// prefix fetches only the changed files, through GET /diff, while a merge
// outside it fetches nothing. The check after the diff reads only the paths
// it touched (proposal 4.4): a local edit elsewhere waits for the full
// check (TestFollowPeriodicVerify).
func TestFollowLiveUpdate(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	var res result
	wg.Add(1)
	go func() {
		defer wg.Done()
		res = runCtx(t, ctx, fx.srv, fx.e, "", "follow", kb, fx.dir, "--state", fx.state, "--wait", "1")
	}()
	waitApplied(t, fx, 1)

	// a change outside the prefix: no event for us, nothing fetched
	n := len(fx.srv.Requests())
	fx.srv.Commit(map[string]*string{"/hum/other.md": clienttest.Str("outside 2\n")}, nil)
	time.Sleep(50 * time.Millisecond)
	if paths, _ := followFetched(t, fx.srv, n); len(paths) != 0 {
		t.Fatalf("outside change fetched %v", paths)
	}

	// someone edits a file locally that the next merge does not touch
	c := filepath.Join(fx.dir, "sub", "deep", "c.md")
	_ = os.Chmod(c, 0o644)
	if err := os.WriteFile(c, []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	n = len(fx.srv.Requests())
	seq := fx.srv.Commit(map[string]*string{
		"/hum/kb/a.md":     clienttest.Str("alpha 2\n"),
		"/hum/kb/new.md":   clienttest.Str("new\n"),
		"/hum/kb/copy.md":  clienttest.Str("bravo\n"), // same bytes as sub/b.md: copied, not fetched
		"/hum/kb/sub/b.md": nil,
	}, map[string]string{"/hum/kb/sub/same-as-a.md": "exec"})
	waitApplied(t, fx, seq)
	cancel()
	wg.Wait()

	paths, _ := followFetched(t, fx.srv, n)
	want := []string{"/hum/kb/a.md", "/hum/kb/new.md"}
	if !reflect.DeepEqual(paths, want) {
		t.Errorf("fetched %v, want %v", paths, want)
	}
	diffs := 0
	for _, r := range fx.srv.Requests()[n:] {
		if r.Path == "/diff" {
			diffs++
			if !strings.Contains(r.Query, "from=main%401") || !strings.Contains(r.Query, "prefix=%2Fhum%2Fkb%2F") {
				t.Errorf("diff query %s", r.Query)
			}
		}
	}
	if diffs != 1 {
		t.Errorf("%d diff calls", diffs)
	}
	if followReadLocal(t, fx.dir, "a.md") != "alpha 2\n" || followReadLocal(t, fx.dir, "copy.md") != "bravo\n" {
		t.Error("contents wrong after update")
	}
	if followReadLocal(t, fx.dir, "sub/deep/c.md") != "tampered\n" {
		t.Error("the update read a path it did not touch")
	}
	for _, r := range fx.srv.Requests()[n:] {
		if r.Path == "/tree" {
			t.Errorf("the update listed the whole tree: %s", r.Query)
		}
	}
	if _, err := os.Lstat(filepath.Join(fx.dir, "sub", "b.md")); err == nil {
		t.Error("sub/b.md not removed")
	}
	if p := perm(t, fx.dir, "sub/same-as-a.md"); p != 0o555 {
		t.Errorf("chmod not applied: %o", p)
	}
	if strings.Contains(res.stderr, "repairing") {
		t.Errorf("repair warning after a clean diff: %s", res.stderr)
	}
	// one JSON line per update
	lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
	var last map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatalf("output %q: %v", res.stdout, err)
	}
	files := kbFiles()
	files["/hum/kb/a.md"], files["/hum/kb/new.md"], files["/hum/kb/copy.md"] = "alpha 2\n", "new\n", "bravo\n"
	delete(files, "/hum/kb/sub/b.md")
	if last["event"] != "update" || last["tree_hash"] != expectedHash(files, map[string]string{"/hum/kb/sub/same-as-a.md": "exec"}) ||
		last["repaired"] != float64(0) || last["reused"] != float64(1) {
		t.Errorf("last line %v", last)
	}
}

func waitApplied(t *testing.T, fx *followFixture, seq int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(fx.state); err == nil {
			var st followState
			if json.Unmarshal(data, &st) == nil && st.Applied >= seq && st.Pending == nil {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("follow did not reach main@%d", seq)
}

// TestFollowReconnectAfterGap is the roadmap check: the follower is away
// while main moves on (10 minutes of merges, stood in for by several merges
// between two runs), then comes back from its saved cursor and fetches only
// what it lacks, and the tree hashes agree.
func TestFollowReconnectAfterGap(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	fx.srv.Commit(map[string]*string{"/hum/kb/first.md": clienttest.Str("first\n")}, nil) // so the cursor is not 0
	fx.mustOnce(t)
	saved := fx.readState(t)
	if saved.Cursor == 0 {
		t.Fatal("cursor not saved")
	}

	// while away
	fx.srv.Commit(map[string]*string{"/hum/kb/a.md": clienttest.Str("alpha 2\n")}, nil)
	fx.srv.Commit(map[string]*string{"/hum/kb/a.md": clienttest.Str("alpha 3\n")}, nil) // changed twice
	fx.srv.Commit(map[string]*string{"/hum/other.md": clienttest.Str("outside 2\n")}, nil)
	fx.srv.Commit(map[string]*string{"/hum/kb/sub/deep/c.md": clienttest.Str("charlie 2\n")}, nil)
	fx.srv.Commit(map[string]*string{"/hum/kb/sub/deep/c.md": clienttest.Str("charlie\n")}, nil) // changed back
	fx.srv.Commit(map[string]*string{"/hum/kb/sub/b.md": nil, "/hum/kb/moved/b.md": clienttest.Str("bravo\n")}, nil)
	fx.srv.Commit(map[string]*string{"/hum/kb/added.md": clienttest.Str("added\n"),
		"/hum/kb/cached.md": clienttest.Str("charlie\n")}, nil) // bytes already on disk
	seq := fx.srv.Commit(nil, map[string]string{"/hum/kb/a.md": "exec"}) // mode only

	n := len(fx.srv.Requests())
	out := fx.mustOnce(t)
	reqs := fx.srv.Requests()[n:]
	var firstEvents string
	for _, r := range reqs {
		if r.Path == "/events" {
			firstEvents = r.Query
			break
		}
	}
	if !strings.Contains(firstEvents, "after="+followItoa(saved.Cursor)) {
		t.Errorf("first events call %q does not start at the saved cursor %d", firstEvents, saved.Cursor)
	}
	paths, _ := followFetched(t, fx.srv, n)
	if want := []string{"/hum/kb/a.md", "/hum/kb/added.md"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("fetched %v, want only %v", paths, want)
	}
	files := kbFiles()
	files["/hum/kb/a.md"], files["/hum/kb/added.md"], files["/hum/kb/cached.md"] = "alpha 3\n", "added\n", "charlie\n"
	files["/hum/kb/first.md"] = "first\n"
	delete(files, "/hum/kb/sub/b.md")
	files["/hum/kb/moved/b.md"] = "bravo\n"
	if out["applied_seq"] != float64(seq) || out["tree_hash"] != expectedHash(files, map[string]string{"/hum/kb/a.md": "exec"}) {
		t.Errorf("summary %v", out)
	}
	if out["reused"] != float64(2) || out["removed"] != float64(1) {
		t.Errorf("want moved/b.md and cached.md reused and sub/b.md removed: %v", out)
	}
	if _, err := os.Stat(filepath.Join(fx.dir, "sub", "b.md")); err == nil {
		t.Error("old name of the moved file is still there")
	}
	if st := fx.readState(t); st.Cursor != fx.srv.LastEventID() || st.Applied != seq {
		t.Errorf("state cursor %d applied %d, want %d %d", st.Cursor, st.Applied, fx.srv.LastEventID(), seq)
	}
}

func followItoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestFollowCursorExpired(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	fx.srv.Commit(map[string]*string{"/hum/kb/first.md": clienttest.Str("first\n")}, nil)
	fx.mustOnce(t)
	fx.srv.Commit(map[string]*string{"/hum/kb/a.md": clienttest.Str("alpha 2\n")}, nil)
	seq := fx.srv.Commit(map[string]*string{"/hum/kb/z.md": clienttest.Str("zulu\n")}, nil)
	fx.srv.ExpireEvents(fx.srv.LastEventID())

	n := len(fx.srv.Requests())
	r := fx.once(t)
	if r.code != 0 {
		t.Fatalf("exit %d: %s %s", r.code, r.stdout, r.stderr)
	}
	out := r.out(t)
	if !strings.Contains(r.stderr, "cleaned up") {
		t.Errorf("no warning: %s", r.stderr)
	}
	paths, _ := followFetched(t, fx.srv, n)
	if want := []string{"/hum/kb/a.md", "/hum/kb/z.md"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("fetched %v, want %v", paths, want)
	}
	if out["applied_seq"] != float64(seq) {
		t.Errorf("summary %v", out)
	}
	if st := fx.readState(t); st.Cursor != fx.srv.LastEventID() {
		t.Errorf("cursor %d, want %d", st.Cursor, fx.srv.LastEventID())
	}
}

func TestFollowLocalChanges(t *testing.T) {
	fx := newFollowFixture(t, kbFiles())
	fx.mustOnce(t)
	a := filepath.Join(fx.dir, "a.md")
	_ = os.Chmod(a, 0o644)
	if err := os.WriteFile(a, []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	b := filepath.Join(fx.dir, "sub", "b.md")
	_ = os.Chmod(b, 0o755) // +x and writable
	if err := os.Remove(filepath.Join(fx.dir, "sub", "deep", "c.md")); err != nil {
		t.Fatal(err)
	}

	n := len(fx.srv.Requests())
	r := fx.once(t)
	if r.code != 0 {
		t.Fatalf("exit %d: %s %s", r.code, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stderr, "a.md was changed locally") || !strings.Contains(r.stderr, "sub/b.md was changed locally") {
		t.Errorf("warnings: %s", r.stderr)
	}
	if followReadLocal(t, fx.dir, "a.md") != "alpha\n" || perm(t, fx.dir, "a.md") != 0o444 || perm(t, fx.dir, "sub/b.md") != 0o444 {
		t.Error("local changes not replaced by main's")
	}
	// a.md is copied from sub/same-as-a.md; c.md has no copy on disk
	if paths, _ := followFetched(t, fx.srv, n); !reflect.DeepEqual(paths, []string{"/hum/kb/sub/deep/c.md"}) {
		t.Errorf("fetched %v", paths)
	}
	if out := r.out(t); out["tree_hash"] != expectedHash(kbFiles(), nil) {
		t.Errorf("tree hash %v", out["tree_hash"])
	}

	// a file hum did not write stops the run and stays
	extra := filepath.Join(fx.dir, "sub", "notes.txt")
	if err := os.WriteFile(extra, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = fx.once(t)
	if r.code == 0 || !strings.Contains(r.stdout, "sub/notes.txt") {
		t.Fatalf("extra file: exit %d %s", r.code, r.stdout)
	}
	if followReadLocal(t, fx.dir, "sub/notes.txt") != "mine" {
		t.Error("user file removed")
	}
}

// TestFollowCrashMidWrite stops a checkout halfway (a file that cannot be
// downloaded, after 100+ files are written) with a half-written temporary
// file left behind, then checks that the next run finishes it, fetching
// only what is missing.
func TestFollowCrashMidWrite(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < 150; i++ {
		files[kb+"many/f"+string(rune('a'+i/26))+string(rune('a'+i%26))+".md"] = "file " + followItoa(int64(i)) + "\n"
	}
	big := strings.Repeat("big file\n", 100)
	files[kb+"zz-big.bin"] = big
	fx := newFollowFixture(t, files)
	fx.srv.InlineLimit = 512
	old := followTreeLimit
	followTreeLimit = 7 // page every directory listing
	defer func() { followTreeLimit = old }()

	fx.srv.FailDownloads(3) // the URL, then two fresh ones, all refused
	r := fx.once(t)
	if r.code == 0 {
		t.Fatalf("want a failure: %s", r.stdout)
	}
	st := fx.readState(t)
	if st.Applied != 0 || st.Pending == nil || st.Pending.Target != 1 {
		t.Fatalf("state after the crash: applied %d pending %+v", st.Applied, st.Pending)
	}
	ents, _ := os.ReadDir(filepath.Join(fx.dir, "many"))
	if len(ents) != 150 {
		t.Fatalf("%d files written before the failure", len(ents))
	}
	if len(st.TempTokens) != 1 {
		t.Fatalf("temp tokens %v", st.TempTokens)
	}
	half := filepath.Join(fx.dir, "many", tempPrefix+st.TempTokens[0]+"-half")
	if err := os.WriteFile(half, []byte("fil"), 0o600); err != nil {
		t.Fatal(err)
	}

	n := len(fx.srv.Requests())
	out := fx.mustOnce(t)
	paths, downloads := followFetched(t, fx.srv, n)
	if !reflect.DeepEqual(paths, []string{kb + "zz-big.bin"}) || downloads != 1 {
		t.Errorf("after restart fetched %v and %d downloads", paths, downloads)
	}
	if _, err := os.Stat(half); err == nil {
		t.Error("half-written temporary file left")
	}
	// the crashed run's token is cleaned and dropped; only this run's stays
	if st2 := fx.readState(t); len(st2.TempTokens) != 1 || st2.TempTokens[0] == st.TempTokens[0] {
		t.Errorf("temp tokens after restart %v (crashed run %v)", st2.TempTokens, st.TempTokens)
	}
	if followReadLocal(t, fx.dir, "zz-big.bin") != big {
		t.Error("big file wrong")
	}
	if out["tree_hash"] != expectedHash(files, nil) || out["files"] != float64(151) {
		t.Errorf("summary %v", out)
	}
	tree := 0
	for _, r := range fx.srv.Requests()[n:] {
		if r.Path == "/tree" {
			tree++
		}
	}
	if tree < 150/7 {
		t.Errorf("only %d tree pages", tree)
	}
}

func TestFollowExpiredDownloadURL(t *testing.T) {
	big := strings.Repeat("x", 2000)
	fx := newFollowFixture(t, map[string]string{kb + "big.bin": big, kb + "small.md": "s\n"})
	fx.srv.InlineLimit = 1000
	fx.srv.FailDownloads(1)
	out := fx.mustOnce(t)
	paths, downloads := followFetched(t, fx.srv, 0)
	// first batch has both; the fresh URL is asked for big.bin alone
	if !reflect.DeepEqual(paths, []string{kb + "big.bin", kb + "big.bin", kb + "small.md"}) || downloads != 2 {
		t.Errorf("fetched %v, %d downloads", paths, downloads)
	}
	if followReadLocal(t, fx.dir, "big.bin") != big || out["downloaded"] != float64(2) {
		t.Errorf("summary %v", out)
	}
}

func TestFollowRefusesLinkOutside(t *testing.T) {
	fx := newFollowFixture(t, map[string]string{kb + "a.md": "a\n"})
	fx.srv.Commit(map[string]*string{kb + "evil": clienttest.Str("../../etc/passwd")}, map[string]string{kb + "evil": "symlink"})
	r := fx.once(t)
	if r.code == 0 || !strings.Contains(r.stdout, "outside the followed directory") {
		t.Fatalf("exit %d %s", r.code, r.stdout)
	}
	if _, err := os.Lstat(filepath.Join(fx.dir, "evil")); err == nil {
		t.Error("link placed")
	}
}

func TestFollowTreeHash(t *testing.T) {
	base := map[string]followFile{
		"a":   {Type: "file", Mode: "file", Blob: clienttest.Blob("a")},
		"b/c": {Type: "file", Mode: "exec", Blob: clienttest.Blob("c")},
		"l":   {Type: "symlink", Mode: "symlink", Blob: clienttest.Blob("a")},
	}
	h := followTreeHash(base)
	if !strings.HasPrefix(h, "sha256:") || len(h) != 71 || followTreeHash(base) != h {
		t.Fatalf("hash %s", h)
	}
	change := func(f func(m map[string]followFile)) string {
		m := map[string]followFile{}
		for k, v := range base {
			m[k] = v
		}
		f(m)
		return followTreeHash(m)
	}
	for name, f := range map[string]func(map[string]followFile){
		"one byte": func(m map[string]followFile) {
			m["a"] = followFile{Type: "file", Mode: "file", Blob: clienttest.Blob("b")}
		},
		"exec bit": func(m map[string]followFile) {
			m["b/c"] = followFile{Type: "file", Mode: "file", Blob: clienttest.Blob("c")}
		},
		"extra":   func(m map[string]followFile) { m["d"] = base["a"] },
		"missing": func(m map[string]followFile) { delete(m, "l") },
		"renamed": func(m map[string]followFile) { m["a2"] = m["a"]; delete(m, "a") },
		"link to file": func(m map[string]followFile) {
			m["l"] = followFile{Type: "file", Mode: "file", Blob: clienttest.Blob("a")}
		},
	} {
		if change(f) == h {
			t.Errorf("%s: hash unchanged", name)
		}
	}
	if followTreeHash(map[string]followFile{}) == h {
		t.Error("empty tree hashes the same")
	}
}

// TestFollowTreeHashV1Vectors checks followTreeHash against the hum-tree-v1
// vectors agreed in #180 (testdata/treehash-v1.json), case by case.
func TestFollowTreeHashV1Vectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "treehash-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vec struct {
		Format string `json:"format"`
		Cases  []struct {
			Note    string `json:"note"`
			Entries []struct {
				Path    string `json:"path"`
				Type    string `json:"type"`
				Content string `json:"content"`
			} `json:"entries"`
			Want string `json:"want"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &vec); err != nil {
		t.Fatal(err)
	}
	if vec.Format != treeHashV1 {
		t.Fatalf("vectors are for %q, the hash is %q", vec.Format, treeHashV1)
	}
	if len(vec.Cases) < 6 {
		t.Fatalf("%d cases, want at least 6", len(vec.Cases))
	}
	for i, c := range vec.Cases {
		if c.Note == "" || c.Want == "" {
			t.Errorf("case %d: note or want missing", i)
		}
		m := map[string]followFile{}
		for _, e := range c.Entries {
			var ff followFile
			switch e.Type {
			case treeTypeFile, treeTypeExec:
				ff = followFile{Type: "file", Mode: e.Type, Blob: clienttest.Blob(e.Content)}
			case treeTypeSymlink:
				ff = followFile{Type: "symlink", Mode: "symlink", Blob: clienttest.Blob(e.Content)}
			default:
				t.Fatalf("case %d (%s): unknown type %q", i, c.Note, e.Type)
			}
			m[e.Path] = ff
		}
		if got := followTreeHash(m); got != c.Want {
			t.Errorf("case %d (%s): got %s, want %s", i, c.Note, got, c.Want)
		}
	}
}

// TestFollowTreeHashLocalForm: a name the local file system gives back in
// NFD and a link recorded only by its Type hash as the server's view.
func TestFollowTreeHashLocalForm(t *testing.T) {
	server := map[string]followFile{
		"x":     {Type: "file", Mode: "exec", Blob: clienttest.Blob("x")},
		"cafés": {Type: "symlink", Mode: "symlink", Blob: clienttest.Blob("x")},
	}
	local := map[string]followFile{
		"x":      {Type: "file", Mode: "exec", Blob: clienttest.Blob("x")},
		"cafés": {Type: "symlink", Mode: "", Blob: clienttest.Blob("x")},
	}
	if followTreeHash(server) != followTreeHash(local) {
		t.Error("NFD name or a link without mode hashes differently")
	}
}
