package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestIgnoreRules(t *testing.T) {
	ig := newIgnorer()
	for _, l := range []string{"# comment", "", "*.log", "!keep.log", "build/", "/top.txt", "docs/**/gen", "a/*.tmp", "\\#hash"} {
		if r, ok := parseIgnoreLine("", l); ok {
			ig.rules = append(ig.rules, r)
		}
	}
	if r, ok := parseIgnoreLine("sub", "local.txt"); ok {
		ig.rules = append(ig.rules, r)
	}
	cases := []struct {
		path  string
		dir   bool
		want  bool
		under bool // ignoredPath (through a directory)
	}{
		{"x.log", false, true, true},
		{"deep/x.log", false, true, true},
		{"keep.log", false, false, false},
		{"build", true, true, true},
		{"build", false, false, false}, // a file named build is not the build/ directory
		{"src/build/out.o", false, false, true},
		{"top.txt", false, true, true},
		{"sub/top.txt", false, false, false},
		{"docs/gen", true, true, true},
		{"docs/a/b/gen", true, true, true},
		{"a/x.tmp", false, true, true},
		{"a/b/x.tmp", false, false, false},
		{"#hash", false, true, true},
		{"sub/local.txt", false, true, true},
		{"local.txt", false, false, false},
		{"main.go", false, false, false},
	}
	for _, c := range cases {
		if got := ig.ignored(c.path, c.dir); got != c.want {
			t.Errorf("ignored(%q, dir=%v) = %v, want %v", c.path, c.dir, got, c.want)
		}
		if !c.dir {
			if got := ig.ignoredPath(c.path); got != c.under {
				t.Errorf("ignoredPath(%q) = %v, want %v", c.path, got, c.under)
			}
		}
	}
}

func TestSymlinkInside(t *testing.T) {
	for _, c := range []struct {
		rel, target string
		want        bool
	}{
		{"a/link", "b.txt", true},
		{"a/link", "../b.txt", true},
		{"a/link", "../../etc/passwd", false},
		{"link", "/etc/passwd", false},
		{"link", "", false},
		{"a/b/link", "../../x", true},
	} {
		if got := symlinkInside(c.rel, c.target); got != c.want {
			t.Errorf("symlinkInside(%q, %q) = %v", c.rel, c.target, got)
		}
	}
}

func TestHasMarkers(t *testing.T) {
	if !hasMarkers([]byte("a\n<<<<<<< draft\nx\n=======\ny\n>>>>>>> target\n")) || !hasMarkers([]byte("<<<<<<< draft\n")) {
		t.Fatal("markers not found")
	}
	if hasMarkers([]byte("a <<<<<<< b\n")) || hasMarkers([]byte("plain\n")) {
		t.Fatal("false marker")
	}
}

// fakeWS checks out the fake's files into a temp dir and returns it.
func fakeWS(t *testing.T, srv *clienttest.Server) string {
	t.Helper()
	tmp := t.TempDir()
	r := run(t, srv, env{wdKey: tmp}, "", "checkout", "/hum/", "--dir", "w")
	if r.code != 0 {
		t.Fatalf("checkout: %d %s", r.code, r.stdout)
	}
	return filepath.Join(tmp, "w")
}

func TestWorkspaceFakeFlow(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "one\n", "/hum/docs/b.md": "two\n", "/hum/c.md": "three\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)

	if b, _ := os.ReadFile(filepath.Join(dir, "docs/b.md")); string(b) != "two\n" {
		t.Fatalf("docs/b.md = %q", b)
	}
	var st wsState
	raw, err := os.ReadFile(filepath.Join(dir, ".hum/local/state.json"))
	if err != nil || json.Unmarshal(raw, &st) != nil {
		t.Fatalf("index: %v", err)
	}
	if st.Prefix != "/hum/" || st.Line != "main" || st.BaseSeq != 1 || len(st.Files) != 3 || st.Files["a.md"].Blob != clienttest.Blob("one\n") {
		t.Fatalf("index = %+v", st)
	}

	// draft view and checkout agree here, so make the draft view differ:
	// the write must still send the blob recorded at checkout
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("ONE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "c.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs/new.md"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := run(t, srv, env{wdKey: filepath.Join(dir, "docs")}, "", "status")
	if r.code != 0 {
		t.Fatalf("status: %s", r.stdout)
	}
	got := map[string]string{}
	for _, x := range r.out(t)["changes"].([]any) {
		m := x.(map[string]any)
		got[m["path"].(string)] = m["status"].(string)
	}
	if !sameMap(got, map[string]string{"/hum/a.md": "modified", "/hum/c.md": "deleted", "/hum/docs/new.md": "added"}) {
		t.Fatalf("status = %v", got)
	}

	r = run(t, srv, env{wdKey: dir}, "", "write", "-m", "ws edit")
	if r.code != 0 {
		t.Fatalf("write: %s", r.stdout)
	}
	var body struct {
		ExpectedRev int             `json:"expected_rev"`
		Changes     []client.Change `json:"changes"`
	}
	var open struct {
		Title string   `json:"title"`
		Paths []string `json:"paths"`
		Base  string   `json:"base"`
	}
	for _, q := range srv.Requests() {
		switch {
		case q.Method == "POST" && q.Path == "/drafts":
			_ = json.Unmarshal([]byte(q.Body), &open)
		case strings.HasSuffix(q.Path, "/changes"):
			_ = json.Unmarshal([]byte(q.Body), &body)
		}
	}
	if open.Title != "ws edit" || open.Base != "main@1" || strings.Join(open.Paths, ",") != "/hum/a.md,/hum/c.md,/hum/docs/new.md" {
		t.Fatalf("open draft = %+v", open)
	}
	ops := map[string]string{}
	for _, ch := range body.Changes {
		base := ""
		if ch.BaseBlob != nil {
			base = *ch.BaseBlob
		}
		ops[ch.Path] = ch.Op + " " + base
	}
	want := map[string]string{"/hum/a.md": "modify " + clienttest.Blob("one\n"), "/hum/c.md": "delete " + clienttest.Blob("three\n"), "/hum/docs/new.md": "add "}
	if !sameMap(ops, want) || body.ExpectedRev != 0 {
		t.Fatalf("changes = %v (rev %d)", ops, body.ExpectedRev)
	}
	// nothing new: no request with changes
	n := len(srv.Requests())
	if r := run(t, srv, env{wdKey: dir}, "", "write"); r.code != 0 {
		t.Fatalf("second write: %s", r.stdout)
	}
	for _, q := range srv.Requests()[n:] {
		if strings.HasSuffix(q.Path, "/changes") {
			t.Fatal("second write sent changes")
		}
	}
	// a second edit of a.md goes out against what the workspace wrote
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("ONE!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, srv, env{wdKey: dir}, "", "write"); r.code != 0 {
		t.Fatalf("third write: %s", r.stdout)
	}
	last := srv.Requests()[len(srv.Requests())-1]
	if !strings.Contains(last.Body, `"base_blob":"`+clienttest.Blob("ONE\n")+`"`) {
		t.Fatalf("third write body: %s", last.Body)
	}

	r = run(t, srv, env{wdKey: dir}, "", "submit")
	if r.code != 0 {
		t.Fatalf("submit: %s", r.stdout)
	}
	if c, _ := srv.MainFile("/hum/a.md"); c != "ONE!\n" {
		t.Fatalf("main a.md = %q", c)
	}
	if _, ok := srv.MainFile("/hum/c.md"); ok {
		t.Fatal("c.md still on main")
	}
	r = run(t, srv, env{wdKey: dir}, "", "status")
	out := r.out(t)
	if len(out["changes"].([]any)) != 0 || out["base"] != "main@2" || out["draft"] != nil {
		t.Fatalf("status after submit: %v", out)
	}
}

func TestWorkspaceSameSecondEdit(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "aaaa\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)
	p := filepath.Join(dir, "a.md")
	fi, _ := os.Stat(p)
	// same size, same mtime as at checkout: only the racy-second rule
	// (10.3) finds it
	if err := os.WriteFile(p, []byte("bbbb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	r := run(t, srv, env{wdKey: dir}, "", "status")
	if ch := r.out(t)["changes"].([]any); len(ch) != 1 {
		t.Fatalf("same-second edit missed: %s", r.stdout)
	}
	// once the index is older than the file's second, size+mtime is trusted
	w, err := findWorkspace(dir)
	if err != nil || w == nil {
		t.Fatal(err)
	}
	old := fi.ModTime().Add(-time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := w.scan(); err != nil { // records Seen for bbbb at the old mtime
		t.Fatal(err)
	}
	if f := w.st.Files["a.md"]; f.Seen == nil || f.Seen.Blob != clienttest.Blob("bbbb\n") {
		t.Fatalf("seen = %+v", f.Seen)
	}
}

func TestWorkspaceErrors(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n"})
	defer srv.Close()
	tmp := t.TempDir()
	if r := run(t, srv, env{wdKey: tmp}, "", "status"); r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
		t.Fatalf("status outside a workspace: %d %s", r.code, r.stdout)
	}
	if r := run(t, srv, env{wdKey: tmp}, "", "write"); r.code != apierr.ExitUsage {
		t.Fatalf("write outside a workspace: %d %s", r.code, r.stdout)
	}
	if r := run(t, srv, env{wdKey: tmp}, "", "checkout", "hum/", "--dir", "x"); r.code != apierr.ExitUsage {
		t.Fatalf("relative prefix: %d %s", r.code, r.stdout)
	}
	if err := os.WriteFile(filepath.Join(tmp, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, srv, env{wdKey: tmp}, "", "checkout", "/hum/", "--dir", tmp); r.code != apierr.ExitUsage {
		t.Fatalf("non-empty dir: %d %s", r.code, r.stdout)
	}
	dir := fakeWS(t, srv)
	if r := run(t, srv, env{wdKey: dir}, "", "write", "--from", "x"); r.code != apierr.ExitUsage {
		t.Fatalf("write --from without a path: %d %s", r.code, r.stdout)
	}
	if r := run(t, srv, env{wdKey: dir}, "", "diff", "--patch"); r.code != apierr.ExitUsage {
		t.Fatalf("diff --patch in a workspace: %d %s", r.code, r.stdout)
	}
	// .hum/local is never scanned
	if err := os.WriteFile(filepath.Join(dir, ".hum/local/extra"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, srv, env{wdKey: dir}, "", "status"); len(r.out(t)["changes"].([]any)) != 0 {
		t.Fatalf(".hum/local scanned: %s", r.stdout)
	}
}

// A draft named on the command line, or by HUM_DRAFT, that is not the
// workspace's keeps hum submit's plain behaviour even inside a workspace
// (scripts run from a checked-out tree must not write the tree).
func TestWorkspaceOtherDraftIsPlain(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n"})
	defer srv.Close()
	dir := fakeWS(t, srv)
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := client.New(srv.URL, clienttest.Key)
	ctx := context.Background()
	for _, how := range []string{"arg", "env"} {
		p := "/hum/b-" + how + ".md"
		d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "other", Paths: []string{p}}, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{Changes: []client.Change{
			{Path: p, Op: "add", ContentB64: client.InlineContent([]byte("b\n"))}}}, ""); err != nil {
			t.Fatal(err)
		}
		e, args := env{wdKey: dir}, []string{"submit"}
		if how == "arg" {
			args = append(args, d.DraftID)
		} else {
			e["HUM_DRAFT"] = d.DraftID
		}
		if r := run(t, srv, e, "", args...); r.code != 0 || r.out(t)["workspace"] != nil {
			t.Fatalf("%s: submit = %d %s", how, r.code, r.stdout)
		}
	}
	if got, _ := srv.MainFile("/hum/a.md"); got != "a\n" {
		t.Fatalf("the workspace's edit reached main: %q", got)
	}
	w, err := findWorkspace(dir)
	if err != nil || w.st.Draft != "" {
		t.Fatalf("workspace draft = %q (%v)", w.st.Draft, err)
	}
}

// hum sync --to may only name the workspace's own line.
func TestSyncTarget(t *testing.T) {
	w := &workspace{st: &wsState{Line: "main", BaseSeq: 3}}
	for _, c := range []struct{ to, want, code string }{
		{"", "", ""},
		{"main", "", ""},
		{"main@5", "main@5", ""},
		{"5", "main@5", ""},
		{"legacy/x@5", "", string(apierr.InvalidArgument)},
		{"legacy/x", "", "USAGE"},
		{"main@0", "", "USAGE"},
	} {
		got, err := w.syncTarget(c.to)
		if c.code == "" {
			if err != nil || got != c.want {
				t.Errorf("syncTarget(%q) = %q, %v; want %q", c.to, got, err, c.want)
			}
			continue
		}
		var ue *usageError
		ce, ok := client.AsError(err)
		if c.code == "USAGE" && !errors.As(err, &ue) || c.code != "USAGE" && (!ok || string(ce.Code) != c.code) {
			t.Errorf("syncTarget(%q) = %q, %v; want %s", c.to, got, err, c.code)
		}
	}
	w.st.Line = "legacy/x"
	if got, err := w.syncTarget("7"); err != nil || got != "legacy/x@7" {
		t.Errorf("syncTarget(7) on legacy/x = %q, %v", got, err)
	}
	if _, err := w.syncTarget("main@7"); err == nil {
		t.Error("syncTarget(main@7) on a legacy/x workspace: no error")
	}
}

// A sync that stopped while placing files is finished where it was going:
// hum sync without --to goes there, another --to is refused.
func TestResumeTarget(t *testing.T) {
	w := &workspace{st: &wsState{Line: "main", BaseSeq: 10}}
	if got, err := w.resumeTarget(""); err != nil || got != "" {
		t.Errorf("no pending sync: resumeTarget(\"\") = %q, %v", got, err)
	}
	// recorded before a rebase, not placing yet: --to is taken as given
	w.st.Sync = &wsPendingSync{Draft: "d_1", To: "main@12"}
	if got, err := w.resumeTarget("13"); err != nil || got != "main@13" {
		t.Errorf("not placing: resumeTarget(13) = %q, %v", got, err)
	}
	w.st.Sync.Placing = true
	for _, to := range []string{"", "12", "main@12"} {
		if got, err := w.resumeTarget(to); err != nil || got != "main@12" {
			t.Errorf("placing: resumeTarget(%q) = %q, %v; want main@12", to, got, err)
		}
	}
	for _, to := range []string{"13", "main@10", "main"} {
		got, err := w.resumeTarget(to)
		ce, ok := client.AsError(err)
		if !ok || ce.Code != apierr.InvalidArgument || got != "" {
			t.Errorf("placing: resumeTarget(%q) = %q, %v; want INVALID_ARGUMENT", to, got, err)
			continue
		}
		if len(ce.Next) != 2 || !strings.HasPrefix(ce.Next[0], "hum sync  #") || ce.Next[1] != "hum sync --to main@12" {
			t.Errorf("placing: resumeTarget(%q) next = %q", to, ce.Next)
		}
	}
	// another line is still refused as such
	if _, err := w.resumeTarget("legacy/x@5"); err == nil {
		t.Error("placing: resumeTarget(legacy/x@5): no error")
	}
}
