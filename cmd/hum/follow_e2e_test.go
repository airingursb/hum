package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
	"github.com/airingursb/hum/internal/testserver"
)

// hum follow against a real humd (internal/testserver on PostgreSQL), with
// a read-only key that covers only the followed prefix. Skipped without
// HUM_TEST_PG_DSN.

// countingTransport records the paths each POST /files:batchGet asks for
// and the GET /events queries.
type countingTransport struct {
	mu      sync.Mutex
	batches []string
	events  []string
	diffs   []string
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/files:batchGet") && r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		var body struct {
			Files []struct {
				Path string `json:"path"`
			} `json:"files"`
		}
		_ = json.Unmarshal(b, &body)
		c.mu.Lock()
		for _, f := range body.Files {
			c.batches = append(c.batches, f.Path)
		}
		c.mu.Unlock()
	}
	c.mu.Lock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/events"):
		c.events = append(c.events, r.URL.RawQuery)
	case strings.HasSuffix(r.URL.Path, "/diff"):
		c.diffs = append(c.diffs, r.URL.RawQuery)
	}
	c.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

func (c *countingTransport) take() (batches, events, diffs []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	batches, events, diffs = c.batches, c.events, c.diffs
	c.batches, c.events, c.diffs = nil, nil, nil
	sort.Strings(batches)
	return
}

type realFollow struct {
	srv   *testserver.Server
	admin *client.Client
	key   string
	tr    *countingTransport
	dir   string
	state string
	home  string
}

func (rf *realFollow) run(t *testing.T, ctx context.Context, args ...string) result {
	t.Helper()
	vars := map[string]string{"HOME": rf.home, "HUM_KEY": rf.key, "HUM_SERVER": rf.srv.URL}
	var stdout, stderr bytes.Buffer
	a := &app{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr,
		getenv: func(k string) string { return vars[k] },
		tune:   func(c *client.Client) { c.HTTP = &http.Client{Transport: rf.tr} },
	}
	code := a.run(ctx, append([]string{"follow", "/kb/docs/", rf.dir, "--state", rf.state}, args...))
	return result{code, stdout.String(), stderr.String()}
}

// commit merges changes to /kb/ as one changeset and returns its seq.
func (rf *realFollow) commit(t *testing.T, changes ...client.Change) int64 {
	t.Helper()
	ctx := context.Background()
	d, err := rf.admin.OpenDraft(ctx, client.OpenDraftRequest{Title: "follow test", Paths: []string{"/kb/"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	rev, err := rf.admin.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: 0, Changes: changes}, "")
	if err != nil {
		t.Fatal(err)
	}
	m, err := rf.admin.Merge(ctx, d.DraftID, rev.Rev, "")
	if err != nil {
		t.Fatal(err)
	}
	return m.Seq
}

func add(p, content, mode string) client.Change {
	return client.Change{Path: p, Op: "add", Mode: mode, ContentB64: client.InlineContent([]byte(content))}
}

func modify(p, old, content string) client.Change {
	b := clienttest.Blob(old)
	return client.Change{Path: p, Op: "modify", BaseBlob: &b, ContentB64: client.InlineContent([]byte(content))}
}

func del(p, old string) client.Change {
	b := clienttest.Blob(old)
	return client.Change{Path: p, Op: "delete", BaseBlob: &b}
}

func TestFollowRealServer(t *testing.T) {
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx := context.Background()
	srv, err := testserver.Start(ctx, testserver.Options{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	admin := client.New(srv.URL, srv.AdminKey)
	if _, err := admin.CreateRepo(ctx, client.CreateRepoRequest{Name: "kb"}, ""); err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	rf := &realFollow{srv: srv, admin: admin, tr: &countingTransport{}, dir: filepath.Join(base, "docs"),
		state: filepath.Join(base, "state.json"), home: filepath.Join(base, "home")}

	// content as on main, relative to /kb/docs/
	files := map[string]followFile{}
	put := func(rel, content, mode string) {
		typ := "file"
		if mode == "symlink" {
			typ = "symlink"
		}
		files[rel] = followFile{Type: typ, Mode: mode, Blob: clienttest.Blob(content)}
	}
	rf.commit(t,
		add("/kb/docs/a.md", "alpha\n", ""),
		add("/kb/docs/b.md", "bravo\n", ""),
		add("/kb/docs/sub/run.sh", "#!/bin/sh\n", "exec"),
		add("/kb/docs/sub/deep/c.md", "charlie\n", ""),
		add("/kb/docs/link.md", "a.md", "symlink"),
		add("/kb/other.md", "outside\n", ""),
	)
	put("a.md", "alpha\n", "file")
	put("b.md", "bravo\n", "file")
	put("sub/run.sh", "#!/bin/sh\n", "exec")
	put("sub/deep/c.md", "charlie\n", "file")
	put("link.md", "a.md", "symlink")

	// the follower's key reads /kb/docs/ only
	issued, err := admin.IssueKey(ctx, client.IssueKeyRequest{Kind: "service", Name: "follower",
		Paths: []string{"/kb/docs/"}, Ops: []string{"read"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	rf.key = issued.Secret

	// first checkout
	r := rf.run(t, ctx, "--once")
	if r.code != 0 {
		t.Fatalf("checkout: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	out := r.out(t)
	if out["tree_hash"] != followTreeHash(files) {
		t.Fatalf("tree hash %v, want %s (%v)", out["tree_hash"], followTreeHash(files), out)
	}
	batches, _, _ := rf.tr.take()
	if want := []string{"/kb/docs/a.md", "/kb/docs/b.md", "/kb/docs/link.md", "/kb/docs/sub/deep/c.md", "/kb/docs/sub/run.sh"}; !reflect.DeepEqual(batches, want) {
		t.Errorf("checkout fetched %v", batches)
	}
	if p := perm(t, rf.dir, "sub/run.sh"); p != 0o555 {
		t.Errorf("run.sh perm %o", p)
	}
	if _, err := os.Lstat(filepath.Join(base, "other.md")); err == nil {
		t.Error("file outside the prefix written")
	}

	// away: merges inside and outside the prefix, then come back
	saved := mustState(t, rf.state)
	rf.commit(t, modify("/kb/docs/a.md", "alpha\n", "alpha 2\n"))
	rf.commit(t, modify("/kb/docs/a.md", "alpha 2\n", "alpha 3\n"), modify("/kb/other.md", "outside\n", "outside 2\n"))
	rf.commit(t, del("/kb/docs/b.md", "bravo\n"), add("/kb/docs/moved/b.md", "bravo\n", ""),
		add("/kb/docs/new.md", "new\n", ""), add("/kb/docs/again-c.md", "charlie\n", ""))
	put("a.md", "alpha 3\n", "file")
	delete(files, "b.md")
	put("moved/b.md", "bravo\n", "file")
	put("new.md", "new\n", "file")
	put("again-c.md", "charlie\n", "file")

	r = rf.run(t, ctx, "--once")
	if r.code != 0 {
		t.Fatalf("reconnect: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	out = r.out(t)
	batches, events, _ := rf.tr.take()
	if want := []string{"/kb/docs/a.md", "/kb/docs/new.md"}; !reflect.DeepEqual(batches, want) {
		t.Errorf("reconnect fetched %v, want %v", batches, want)
	}
	if len(events) == 0 || !strings.Contains(events[0], fmt.Sprintf("after=%d", saved.Cursor)) {
		t.Errorf("first events call %v, saved cursor %d", events, saved.Cursor)
	}
	if out["tree_hash"] != followTreeHash(files) || out["reused"] != float64(2) {
		t.Errorf("reconnect summary %v", out)
	}

	// live: a merge under the prefix goes through GET /diff
	ctx2, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var live result
	wg.Add(1)
	go func() {
		defer wg.Done()
		live = rf.run(t, ctx2, "--wait", "1")
	}()
	head := mustState(t, rf.state).Applied
	waitFor(t, func() bool { _, ev, _ := peek(rf.tr); return len(ev) > 1 })
	rf.tr.take()
	seq := rf.commit(t, modify("/kb/docs/new.md", "new\n", "newer\n"), del("/kb/docs/sub/deep/c.md", "charlie\n"),
		modify("/kb/other.md", "outside 2\n", "outside 3\n"))
	put("new.md", "newer\n", "file")
	delete(files, "sub/deep/c.md")
	waitFor(t, func() bool { st := mustState(t, rf.state); return st.Applied == seq && st.Pending == nil })
	cancel()
	wg.Wait()
	batches, _, diffs := rf.tr.take()
	if !reflect.DeepEqual(batches, []string{"/kb/docs/new.md"}) {
		t.Errorf("live update fetched %v", batches)
	}
	if len(diffs) != 1 || !strings.Contains(diffs[0], fmt.Sprintf("from=main%%40%d", head)) {
		t.Errorf("diff calls %v", diffs)
	}
	if _, err := os.Lstat(filepath.Join(rf.dir, "sub", "deep")); err == nil {
		t.Error("empty directory sub/deep left behind")
	}
	st := mustState(t, rf.state)
	if st.TreeHash != followTreeHash(files) {
		t.Errorf("tree hash %s, want %s\n%s", st.TreeHash, followTreeHash(files), live.stderr)
	}
	local, err := scanLocal(rf.dir)
	if err != nil {
		t.Fatal(err)
	}
	if followTreeHash(localFiles(local)) != followTreeHash(files) {
		t.Errorf("local tree differs: %v", treeDiff(files, local))
	}
}

func mustState(t *testing.T, p string) followState {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var st followState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func peek(c *countingTransport) (batches, events, diffs []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.batches...), append([]string(nil), c.events...), append([]string(nil), c.diffs...)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out")
}
