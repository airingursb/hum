package main

// End-to-end tests of the workspace (#58 step two) against a whole humd in
// this process (internal/testserver). They need PostgreSQL: set
// HUM_TEST_PG_DSN (a role that may CREATE DATABASE); without it they skip.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/testserver"
)

type wsEnv struct {
	t    *testing.T
	srv  *testserver.Server
	c    *client.Client // the admin key
	home string
	url  string // what hum talks to: the server, or a proxy in front of it
	// placeHook, if set, goes to every hum run (fail placing a file)
	placeHook func(rel string) error
}

func startWS(t *testing.T) *wsEnv {
	t.Helper()
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	srv, err := testserver.Start(ctx, testserver.Options{DSN: dsn})
	if err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, srv.AdminKey)
	if _, err := c.CreateRepo(ctx, client.CreateRepoRequest{Name: "ws"}, ""); err != nil {
		t.Fatalf("create repo: %v", err)
	}
	return &wsEnv{t: t, srv: srv, c: c, home: t.TempDir(), url: srv.URL}
}

// hum runs one command in dir as the admin key.
func (e *wsEnv) hum(dir string, args ...string) result {
	e.t.Helper()
	vars := map[string]string{"HOME": e.home, "HUM_SERVER": e.url, "HUM_KEY": e.srv.AdminKey,
		"HUM_CONFIG": filepath.Join(e.home, "none.yaml")}
	var stdout, stderr bytes.Buffer
	a := &app{wd: dir, stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr,
		getenv: func(k string) string { return vars[k] }, placeHook: e.placeHook}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	code := a.run(ctx, args)
	r := result{code, stdout.String(), stderr.String()}
	e.t.Logf("$ hum %s -> %d %s %s", strings.Join(args, " "), code, strings.TrimSpace(r.stdout), strings.TrimSpace(r.stderr))
	return r
}

func (e *wsEnv) humOK(dir string, args ...string) map[string]any {
	e.t.Helper()
	r := e.hum(dir, args...)
	if r.code != 0 {
		e.t.Fatalf("hum %s: exit %d: %s", strings.Join(args, " "), r.code, r.stdout)
	}
	return r.out(e.t)
}

// commit writes files straight to main through the API, as another writer
// would: path -> content, "" deletes.
func (e *wsEnv) commit(files map[string]string, exec ...string) int64 {
	e.t.Helper()
	ctx := context.Background()
	var paths []string
	for p := range files {
		paths = append(paths, p)
	}
	d, err := e.c.OpenDraft(ctx, client.OpenDraftRequest{Title: "other writer", Paths: paths}, "")
	if err != nil {
		e.t.Fatal(err)
	}
	var changes []client.Change
	for p, content := range files {
		noHints := false
		f, err := e.c.ReadFile(ctx, client.ReadFileRequest{Path: p, Ref: "draft/" + d.DraftID, Hints: &noHints})
		exists := err == nil && f.Exists
		ch := client.Change{Path: p}
		switch {
		case content == "":
			blob := f.Blob
			ch.Op, ch.BaseBlob = "delete", &blob
		case exists:
			blob := f.Blob
			ch.Op, ch.BaseBlob = "modify", &blob
		default:
			ch.Op = "add"
		}
		if content != "" {
			data := []byte(content)
			if len(data) > client.InlineContentLimit {
				up, err := e.c.UploadContent(ctx, d.DraftID, data)
				if err != nil {
					e.t.Fatal(err)
				}
				ch.NewBlob = up.SHA256
			} else {
				ch.ContentB64 = client.InlineContent(data)
			}
			for _, x := range exec {
				if x == p {
					ch.Mode = "exec"
				}
			}
		}
		changes = append(changes, ch)
	}
	r, err := e.c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: d.Rev, Changes: changes}, "")
	if err != nil {
		e.t.Fatal(err)
	}
	m, err := e.c.Merge(ctx, d.DraftID, r.Rev, "")
	if err != nil {
		e.t.Fatal(err)
	}
	return m.Seq
}

func (e *wsEnv) mainFile(p string) string {
	e.t.Helper()
	noHints := false
	f, err := e.c.ReadFile(context.Background(), client.ReadFileRequest{Path: p, Hints: &noHints})
	if err != nil {
		e.t.Fatalf("read %s: %v", p, err)
	}
	if f.Content == nil {
		e.t.Fatalf("%s has no text content", p)
	}
	return *f.Content
}

func readFileT(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeFileT(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func statusPaths(t *testing.T, out map[string]any) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, x := range out["changes"].([]any) {
		m := x.(map[string]any)
		got[m["path"].(string)] = m["status"].(string)
	}
	return got
}

const threeLines = "line1\nline2\nline3\n"

// checkout -> edit -> status -> write -> submit, with an exec file, an
// ignored file and a file over 1 MB both ways.
func TestWorkspaceE2ECheckoutWriteSubmit(t *testing.T) {
	e := startWS(t)
	big := strings.Repeat("0123456789abcdef", 70000) // 1.1 MB
	seq := e.commit(map[string]string{
		"/ws/a.txt": threeLines, "/ws/sub/run.sh": "#!/bin/sh\necho hi\n",
		"/ws/big.txt": big, "/ws/.gitignore": "*.log\nbuild/\n",
	}, "/ws/sub/run.sh")

	tmp := t.TempDir()
	out := e.humOK(tmp, "checkout", "/ws/", "--dir", "w")
	dir := filepath.Join(tmp, "w")
	if out["base"] != "main@"+itoa(seq) || out["files"].(float64) != 4 {
		t.Fatalf("checkout: %v", out)
	}
	if readFileT(t, filepath.Join(dir, "a.txt")) != threeLines || readFileT(t, filepath.Join(dir, "big.txt")) != big {
		t.Fatal("checked-out content differs")
	}
	if fi, err := os.Stat(filepath.Join(dir, "sub/run.sh")); err != nil || fi.Mode()&0o111 == 0 {
		t.Fatalf("run.sh not executable: %v %v", fi, err)
	}
	if out := e.humOK(dir, "status"); len(out["changes"].([]any)) != 0 || out["draft"] != nil {
		t.Fatalf("fresh status: %v", out)
	}

	// a second checkout into a non-empty directory is refused
	if r := e.hum(tmp, "checkout", "/ws/", "--dir", "w"); r.code != apierr.ExitUsage {
		t.Fatalf("checkout into non-empty dir: %d %s", r.code, r.stdout)
	}

	writeFileT(t, filepath.Join(dir, "a.txt"), "LINE1\nline2\nline3\n")
	writeFileT(t, filepath.Join(dir, "new/c.txt"), "new file\n")
	writeFileT(t, filepath.Join(dir, "debug.log"), "ignored\n")
	writeFileT(t, filepath.Join(dir, "build/out.txt"), "ignored too\n")
	writeFileT(t, filepath.Join(dir, "big.txt"), big+"tail\n")
	if err := os.Chmod(filepath.Join(dir, "sub/run.sh"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	got := statusPaths(t, e.humOK(sub, "status")) // from a subdirectory
	want := map[string]string{"/ws/a.txt": "modified", "/ws/new/c.txt": "added", "/ws/big.txt": "modified", "/ws/sub/run.sh": "mode"}
	if !sameMap(got, want) {
		t.Fatalf("status = %v, want %v", got, want)
	}
	if d := statusPaths(t, e.humOK(dir, "diff")); !sameMap(d, want) {
		t.Fatalf("diff = %v", d)
	}

	w := e.humOK(dir, "write", "-m", "edit in a workspace")
	ws := w["workspace"].(map[string]any)
	if ws["opened"] != true || len(ws["written"].([]any)) != 4 {
		t.Fatalf("write: %v", w)
	}
	id := w["draft_id"].(string)
	st := e.humOK(dir, "status")
	if st["unwritten"].(float64) != 0 || st["draft"].(map[string]any)["draft_id"] != id {
		t.Fatalf("status after write: %v", st)
	}
	// writing again with nothing new is a no-op
	if w2 := e.humOK(dir, "write"); len(w2["workspace"].(map[string]any)["written"].([]any)) != 0 {
		t.Fatalf("second write: %v", w2)
	}
	// one more edit, outside the declared paths: the workspace's own draft grows
	writeFileT(t, filepath.Join(dir, "d.txt"), "d\n")
	if err := os.Remove(filepath.Join(dir, "new/c.txt")); err != nil {
		t.Fatal(err)
	}
	e.humOK(dir, "write", "-m", "more")

	s := e.humOK(dir, "submit")
	if s["merged"] != true {
		t.Fatalf("submit: %v", s)
	}
	if e.mainFile("/ws/a.txt") != "LINE1\nline2\nline3\n" || e.mainFile("/ws/d.txt") != "d\n" {
		t.Fatal("main lacks the workspace's edits")
	}
	noHints := false
	if f, err := e.c.ReadFile(context.Background(), client.ReadFileRequest{Path: "/ws/sub/run.sh", Hints: &noHints}); err != nil || f.Mode != "file" {
		t.Fatalf("run.sh on main: %+v %v", f, err)
	}
	if f, err := e.c.ReadFile(context.Background(), client.ReadFileRequest{Path: "/ws/big.txt", Hints: &noHints}); err != nil || f.Blob != client.BlobOf([]byte(big+"tail\n")) {
		t.Fatalf("big.txt on main: %+v %v", f, err)
	}
	if f, err := e.c.ReadFile(context.Background(), client.ReadFileRequest{Path: "/ws/new/c.txt", Hints: &noHints}); err == nil && f.Exists {
		t.Fatal("new/c.txt should be gone after write+rm")
	}
	if f, err := e.c.ReadFile(context.Background(), client.ReadFileRequest{Path: "/ws/debug.log", Hints: &noHints}); err == nil && f.Exists {
		t.Fatal("ignored file was written")
	}
	st = e.humOK(dir, "status")
	if len(st["changes"].([]any)) != 0 || st["draft"] != nil || st["base"] != "main@"+itoa(int64(s["seq"].(float64))) {
		t.Fatalf("status after submit: %v", st)
	}
}

// A stale workspace: another writer changed a file after checkout. The
// later submit merges three-way, or answers MERGE_CONFLICT; it never
// overwrites the other change. Then hum sync shows the conflict as markers
// and hum resolve settles it from the file.
func TestWorkspaceE2EStaleWorkspace(t *testing.T) {
	e := startWS(t)
	e.commit(map[string]string{"/ws/a.txt": threeLines, "/ws/b.txt": threeLines})
	tmp := t.TempDir()
	e.humOK(tmp, "checkout", "/ws/", "--dir", "w")
	dir := filepath.Join(tmp, "w")

	// other writer: line3 of a.txt, line1 of b.txt
	e.commit(map[string]string{"/ws/a.txt": "line1\nline2\nOTHER3\n", "/ws/b.txt": "OTHER1\nline2\nline3\n"})

	// different lines of a.txt: three-way merge keeps both
	writeFileT(t, filepath.Join(dir, "a.txt"), "MINE1\nline2\nline3\n")
	e.humOK(dir, "write", "-m", "a")
	s := e.humOK(dir, "submit")
	if s["merged"] != true {
		t.Fatalf("submit: %v", s)
	}
	if got := e.mainFile("/ws/a.txt"); got != "MINE1\nline2\nOTHER3\n" {
		t.Fatalf("a.txt on main = %q, want both changes", got)
	}
	// the workspace moved on and now holds the merged file
	if got := readFileT(t, filepath.Join(dir, "a.txt")); got != "MINE1\nline2\nOTHER3\n" {
		t.Fatalf("workspace a.txt after submit = %q", got)
	}

	// a stale edit of the same line: MERGE_CONFLICT, main keeps the other side
	e.commit(map[string]string{"/ws/b.txt": "AGAIN1\nline2\nline3\n"})
	writeFileT(t, filepath.Join(dir, "b.txt"), "MINE1\nline2\nline3\n")
	r := e.hum(dir, "submit")
	if r.code != apierr.ExitReread || r.errCode(t) != string(apierr.MergeConflict) {
		t.Fatalf("stale submit: %d %s", r.code, r.stdout)
	}
	if got := e.mainFile("/ws/b.txt"); got != "AGAIN1\nline2\nline3\n" {
		t.Fatalf("b.txt on main = %q, the other writer's change is lost", got)
	}

	// hum sync: the draft moves on, the conflict shows as markers
	r = e.hum(dir, "sync")
	if r.code != apierr.ExitReread || r.errCode(t) != string(apierr.MergeConflict) {
		t.Fatalf("sync: %d %s", r.code, r.stdout)
	}
	b := readFileT(t, filepath.Join(dir, "b.txt"))
	if !strings.Contains(b, "<<<<<<< draft\nMINE1\n") || !strings.Contains(b, "=======\nAGAIN1\n>>>>>>> target\n") {
		t.Fatalf("b.txt markers:\n%s", b)
	}
	st := e.humOK(dir, "status")
	if c := st["conflicts"].([]any); len(c) != 1 || c[0] != "/ws/b.txt" {
		t.Fatalf("status conflicts: %v", st)
	}
	// resolving with markers still in is refused; write skips the file
	if r := e.hum(dir, "resolve", "b.txt"); r.code == 0 {
		t.Fatalf("resolve with markers: %s", r.stdout)
	}
	writeFileT(t, filepath.Join(dir, "b.txt"), "BOTH1\nline2\nline3\n")
	e.humOK(dir, "resolve", "b.txt")
	s = e.humOK(dir, "submit")
	if s["merged"] != true || e.mainFile("/ws/b.txt") != "BOTH1\nline2\nline3\n" {
		t.Fatalf("submit after resolve: %v / %q", s, e.mainFile("/ws/b.txt"))
	}
}

// hum sync with unwritten local edits and no draft: untouched files are
// updated, edited ones merged, clashing ones get local markers, and write
// refuses to send a file that still has them.
func TestWorkspaceE2ESyncLocalEdits(t *testing.T) {
	e := startWS(t)
	e.commit(map[string]string{"/ws/a.txt": threeLines, "/ws/b.txt": threeLines, "/ws/c.txt": threeLines})
	tmp := t.TempDir()
	e.humOK(tmp, "checkout", "/ws/", "--dir", "w")
	dir := filepath.Join(tmp, "w")

	writeFileT(t, filepath.Join(dir, "a.txt"), "MINE1\nline2\nline3\n")
	writeFileT(t, filepath.Join(dir, "b.txt"), "MINE1\nline2\nline3\n")
	seq := e.commit(map[string]string{"/ws/a.txt": "line1\nline2\nUP3\n", "/ws/b.txt": "UP1\nline2\nline3\n",
		"/ws/c.txt": "c changed\n", "/ws/new.txt": "new\n"})

	r := e.hum(dir, "sync")
	if r.code != apierr.ExitReread {
		t.Fatalf("sync: %d %s", r.code, r.stdout)
	}
	var det wsSyncReport
	ce := r.out(t)["error"].(map[string]any)
	raw, _ := json.Marshal(ce["details"])
	_ = json.Unmarshal(raw, &det)
	if det.To != "main@"+itoa(seq) || len(det.Conflicts) != 1 || det.Conflicts[0].Path != "/ws/b.txt" || det.Conflicts[0].Where != "local" {
		t.Fatalf("sync report: %+v", det)
	}
	if got := readFileT(t, filepath.Join(dir, "a.txt")); got != "MINE1\nline2\nUP3\n" {
		t.Fatalf("a.txt = %q", got)
	}
	if readFileT(t, filepath.Join(dir, "c.txt")) != "c changed\n" || readFileT(t, filepath.Join(dir, "new.txt")) != "new\n" {
		t.Fatal("untouched files were not updated")
	}
	got := statusPaths(t, e.humOK(dir, "status"))
	if !sameMap(got, map[string]string{"/ws/a.txt": "modified", "/ws/b.txt": "modified"}) {
		t.Fatalf("status after sync: %v", got)
	}
	w := e.humOK(dir, "write")
	ws := w["workspace"].(map[string]any)
	if len(ws["written"].([]any)) != 1 || len(ws["skipped"].([]any)) != 1 {
		t.Fatalf("write with markers: %v", w)
	}
	writeFileT(t, filepath.Join(dir, "b.txt"), "UP1+MINE1\nline2\nline3\n")
	e.humOK(dir, "write")
	if s := e.humOK(dir, "submit"); s["merged"] != true {
		t.Fatalf("submit: %v", s)
	}
	if e.mainFile("/ws/b.txt") != "UP1+MINE1\nline2\nline3\n" || e.mainFile("/ws/a.txt") != "MINE1\nline2\nUP3\n" {
		t.Fatal("main lacks the merged edits")
	}
}

// hum sync with a live draft: the server rebases the draft (auto-merging
// what it wrote), the workspace takes the merged content, and an unwritten
// edit on top of a written file is merged locally.
func TestWorkspaceE2ESyncLiveDraft(t *testing.T) {
	e := startWS(t)
	five := "l1\nl2\nl3\nl4\nl5\n"
	e.commit(map[string]string{"/ws/a.txt": five, "/ws/b.txt": five})
	tmp := t.TempDir()
	e.humOK(tmp, "checkout", "/ws/", "--dir", "w")
	dir := filepath.Join(tmp, "w")

	writeFileT(t, filepath.Join(dir, "a.txt"), "MINE1\nl2\nl3\nl4\nl5\n")
	id := e.humOK(dir, "write", "-m", "a")["draft_id"].(string)
	writeFileT(t, filepath.Join(dir, "a.txt"), "MINE1\nl2\nMINE3\nl4\nl5\n") // not written
	seq := e.commit(map[string]string{"/ws/a.txt": "l1\nl2\nl3\nl4\nUP5\n", "/ws/b.txt": "b up\n"})

	s := e.humOK(dir, "sync")
	ws := s["workspace"].(map[string]any)
	if ws["to"] != "main@"+itoa(seq) || ws["draft_id"] != id || len(ws["merged"].([]any)) != 1 {
		t.Fatalf("sync: %v", s)
	}
	if got := readFileT(t, filepath.Join(dir, "a.txt")); got != "MINE1\nl2\nMINE3\nl4\nUP5\n" {
		t.Fatalf("a.txt = %q", got)
	}
	if readFileT(t, filepath.Join(dir, "b.txt")) != "b up\n" {
		t.Fatal("b.txt not updated")
	}
	st := e.humOK(dir, "status")
	if st["unwritten"].(float64) != 1 || st["base"] != "main@"+itoa(seq) {
		t.Fatalf("status: %v", st)
	}
	if s := e.humOK(dir, "submit"); s["merged"] != true {
		t.Fatalf("submit: %v", s)
	}
	if got := e.mainFile("/ws/a.txt"); got != "MINE1\nl2\nMINE3\nl4\nUP5\n" {
		t.Fatalf("main a.txt = %q", got)
	}
}

// hum sync that fails after the server rebased the draft (here GET /diff)
// leaves the draft on the new base and the workspace on the old one; the
// next hum sync finishes the job instead of answering BASE_MISMATCH.
func TestWorkspaceE2ESyncResumesAfterRebase(t *testing.T) {
	e := startWS(t)
	five := "l1\nl2\nl3\nl4\nl5\n"
	e.commit(map[string]string{"/ws/a.txt": five, "/ws/b.txt": five})
	var failDiff atomic.Bool
	target, _ := url.Parse(e.srv.URL)
	rp := httputil.NewSingleHostReverseProxy(target)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/diff") && failDiff.CompareAndSwap(true, false) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"INVALID_ARGUMENT","message":"injected failure","next":[]}}`))
			return
		}
		rp.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	e.url = proxy.URL

	tmp := t.TempDir()
	e.humOK(tmp, "checkout", "/ws/", "--dir", "w")
	dir := filepath.Join(tmp, "w")
	writeFileT(t, filepath.Join(dir, "a.txt"), "MINE1\nl2\nl3\nl4\nl5\n")
	id := e.humOK(dir, "write", "-m", "a")["draft_id"].(string)
	base := e.humOK(dir, "status")["base"]
	seq := e.commit(map[string]string{"/ws/a.txt": "l1\nl2\nl3\nl4\nUP5\n", "/ws/b.txt": "b up\n"})

	failDiff.Store(true)
	if r := e.hum(dir, "sync"); r.code == 0 {
		t.Fatalf("sync with a failing diff: %s", r.stdout)
	}
	d, err := e.c.GetDraft(context.Background(), id)
	if err != nil || d.Base.Seq != seq {
		t.Fatalf("draft after the failed sync: %+v %v (the rebase should have happened)", d, err)
	}
	st := e.humOK(dir, "status")
	if st["base"] != base || st["sync_interrupted"] != true {
		t.Fatalf("status after the failed sync: %v", st)
	}
	// writing now would compare against the wrong base
	if r := e.hum(dir, "write"); r.errCode(t) != string(apierr.BaseMismatch) {
		t.Fatalf("write mid-sync: %d %s", r.code, r.stdout)
	}

	s := e.humOK(dir, "sync")
	if ws := s["workspace"].(map[string]any); ws["to"] != "main@"+itoa(seq) || ws["draft_id"] != id {
		t.Fatalf("resumed sync: %v", s)
	}
	if got := readFileT(t, filepath.Join(dir, "a.txt")); got != "MINE1\nl2\nl3\nl4\nUP5\n" {
		t.Fatalf("a.txt = %q", got)
	}
	if readFileT(t, filepath.Join(dir, "b.txt")) != "b up\n" {
		t.Fatal("b.txt not updated")
	}
	st = e.humOK(dir, "status")
	if st["base"] != "main@"+itoa(seq) || st["sync_interrupted"] != false || len(st["changes"].([]any)) != 1 || st["unwritten"].(float64) != 0 {
		t.Fatalf("status after the resumed sync: %v", st)
	}
	if s := e.humOK(dir, "submit"); s["merged"] != true || e.mainFile("/ws/a.txt") != "MINE1\nl2\nl3\nl4\nUP5\n" {
		t.Fatalf("submit: %v", s)
	}
}

// A hum sync --to that stops while placing files is finished where it was
// going: q.txt is placed at main@12 and z.txt fails, then main@13 puts
// q.txt back as at the base, so it is not in a 10 -> 13 diff. hum sync
// without --to finishes at 12 (and a later one goes on to 13); another
// --to, the old base or the head, is refused instead of leaving q.txt on
// 12 unreported (Yuting's review on #86).
func TestWorkspaceE2EResumedSyncKeepsItsTarget(t *testing.T) {
	for _, how := range []string{"no --to", "same --to", "other --to"} {
		t.Run(how, func(t *testing.T) {
			e := startWS(t)
			base := e.commit(map[string]string{"/ws/q.txt": "q base\n", "/ws/z.txt": "z base\n"})
			tmp := t.TempDir()
			e.humOK(tmp, "checkout", "/ws/", "--dir", "w")
			dir := filepath.Join(tmp, "w")
			mid := e.commit(map[string]string{"/ws/q.txt": "q mid\n", "/ws/z.txt": "z mid\n"})
			head := e.commit(map[string]string{"/ws/q.txt": "q base\n"})

			var fail atomic.Bool
			fail.Store(true)
			e.placeHook = func(rel string) error {
				if rel == "z.txt" && fail.CompareAndSwap(true, false) {
					return errors.New("injected failure")
				}
				return nil
			}
			if r := e.hum(dir, "sync", "--to", itoa(mid)); r.code == 0 {
				t.Fatalf("sync that cannot place z.txt: %s", r.stdout)
			}
			if readFileT(t, filepath.Join(dir, "q.txt")) != "q mid\n" || readFileT(t, filepath.Join(dir, "z.txt")) != "z base\n" {
				t.Fatal("the failed sync did not stop between q.txt and z.txt")
			}

			if how == "other --to" {
				for _, to := range []string{itoa(head), "main@" + itoa(base), "main"} {
					r := e.hum(dir, "sync", "--to", to)
					if r.code == 0 || r.errCode(t) != string(apierr.InvalidArgument) {
						t.Fatalf("sync --to %s mid-sync: %d %s", to, r.code, r.stdout)
					}
					next, _ := r.out(t)["error"].(map[string]any)["next"].([]any)
					if len(next) != 2 || next[1] != "hum sync --to main@"+itoa(mid) {
						t.Fatalf("sync --to %s mid-sync: next = %v", to, next)
					}
				}
				if st := e.humOK(dir, "status"); st["sync_interrupted"] != true || st["base"] != "main@"+itoa(base) {
					t.Fatalf("status after the refused syncs: %v", st)
				}
				if readFileT(t, filepath.Join(dir, "q.txt")) != "q mid\n" || readFileT(t, filepath.Join(dir, "z.txt")) != "z base\n" {
					t.Fatal("a refused sync changed files")
				}
			}

			args := []string{"sync"}
			if how == "same --to" {
				args = append(args, "--to", "main@"+itoa(mid))
			}
			if ws := e.humOK(dir, args...)["workspace"].(map[string]any); ws["to"] != "main@"+itoa(mid) {
				t.Fatalf("resumed sync went to %v, want main@%d", ws["to"], mid)
			}
			if readFileT(t, filepath.Join(dir, "q.txt")) != "q mid\n" || readFileT(t, filepath.Join(dir, "z.txt")) != "z mid\n" {
				t.Fatal("the resumed sync did not leave the files at main@mid")
			}
			if st := e.humOK(dir, "status"); st["base"] != "main@"+itoa(mid) || st["sync_interrupted"] != false {
				t.Fatalf("status after the resumed sync: %v", st)
			}

			// from a whole main@mid, the next sync goes on to the head
			if ws := e.humOK(dir, "sync")["workspace"].(map[string]any); ws["to"] != "main@"+itoa(head) {
				t.Fatalf("next sync went to %v, want main@%d", ws["to"], head)
			}
			if readFileT(t, filepath.Join(dir, "q.txt")) != "q base\n" || readFileT(t, filepath.Join(dir, "z.txt")) != "z mid\n" {
				t.Fatal("the files are not as at the head")
			}
			if st := e.humOK(dir, "status"); st["base"] != "main@"+itoa(head) || len(st["changes"].([]any)) != 0 {
				t.Fatalf("status at the head: %v", st)
			}
		})
	}
}

// hum sync that stops while placing files (here z.txt cannot be written)
// keeps what it placed; the next hum sync finishes without wrapping the
// conflict markers it already wrote in a second layer, for a conflict in
// the draft (a.txt) and one in unwritten edits (c.txt) alike.
func TestWorkspaceE2ESyncResumesMidPlacement(t *testing.T) {
	for _, withDraft := range []bool{true, false} {
		t.Run(map[bool]string{true: "draft", false: "no draft"}[withDraft], func(t *testing.T) {
			e := startWS(t)
			five := "l1\nl2\nl3\nl4\nl5\n"
			e.commit(map[string]string{"/ws/a.txt": five, "/ws/c.txt": five, "/ws/z.txt": five})
			tmp := t.TempDir()
			e.humOK(tmp, "checkout", "/ws/", "--dir", "w")
			dir := filepath.Join(tmp, "w")
			if withDraft {
				writeFileT(t, filepath.Join(dir, "a.txt"), "MINE1\nl2\nl3\nl4\nl5\n")
				e.humOK(dir, "write", "-m", "a")
			}
			writeFileT(t, filepath.Join(dir, "c.txt"), "MINE1\nl2\nl3\nl4\nl5\n") // not written
			seq := e.commit(map[string]string{"/ws/a.txt": "UP1\nl2\nl3\nl4\nl5\n", "/ws/c.txt": "UP1\nl2\nl3\nl4\nl5\n",
				"/ws/z.txt": "z up\n"})

			var fail atomic.Bool
			fail.Store(true)
			e.placeHook = func(rel string) error {
				if rel == "z.txt" && fail.CompareAndSwap(true, false) {
					return errors.New("injected failure")
				}
				return nil
			}
			if r := e.hum(dir, "sync"); r.code == 0 || r.errCode(t) == string(apierr.MergeConflict) {
				t.Fatalf("sync that cannot place z.txt: %d %s", r.code, r.stdout)
			}
			if readFileT(t, filepath.Join(dir, "z.txt")) != five {
				t.Fatal("z.txt was placed after all")
			}
			if st := e.humOK(dir, "status"); st["sync_interrupted"] != true {
				t.Fatalf("status after the failed sync: %v", st)
			}
			if r := e.hum(dir, "write"); r.errCode(t) != string(apierr.BaseMismatch) {
				t.Fatalf("write mid-sync: %d %s", r.code, r.stdout)
			}

			r := e.hum(dir, "sync")
			if r.code != apierr.ExitReread || r.errCode(t) != string(apierr.MergeConflict) {
				t.Fatalf("resumed sync: %d %s", r.code, r.stdout)
			}
			var det wsSyncReport
			raw, _ := json.Marshal(r.out(t)["error"].(map[string]any)["details"])
			_ = json.Unmarshal(raw, &det)
			want := 1
			if withDraft {
				want = 2
			}
			if det.To != "main@"+itoa(seq) || len(det.Conflicts) != want {
				t.Fatalf("resumed sync report: %+v", det)
			}
			files := []string{"c.txt"}
			if withDraft {
				files = append(files, "a.txt")
			}
			for _, name := range files {
				b := readFileT(t, filepath.Join(dir, name))
				if strings.Count(b, "<<<<<<< ") != 1 || strings.Count(b, ">>>>>>> ") != 1 || !strings.Contains(b, "MINE1\n") || !strings.Contains(b, "UP1\n") {
					t.Fatalf("%s after the resumed sync:\n%s", name, b)
				}
			}
			if readFileT(t, filepath.Join(dir, "z.txt")) != "z up\n" {
				t.Fatal("z.txt not updated by the resumed sync")
			}
			if st := e.humOK(dir, "status"); st["base"] != "main@"+itoa(seq) || st["sync_interrupted"] != false {
				t.Fatalf("status after the resumed sync: %v", st)
			}
		})
	}
}

// hum sync --to with another line is refused, with or without a draft,
// instead of moving the workspace to that number on its own line.
func TestWorkspaceE2ESyncToOtherLine(t *testing.T) {
	e := startWS(t)
	e.commit(map[string]string{"/ws/a.txt": threeLines})
	seq := e.commit(map[string]string{"/ws/a.txt": "changed\n"})
	tmp := t.TempDir()
	e.humOK(tmp, "checkout", "/ws/", "--dir", "w", "--ref", "main@1")
	dir := filepath.Join(tmp, "w")
	for _, withDraft := range []bool{false, true} {
		if withDraft {
			writeFileT(t, filepath.Join(dir, "b.txt"), "b\n")
			e.humOK(dir, "write")
		}
		r := e.hum(dir, "sync", "--to", "legacy/x@"+itoa(seq))
		if r.errCode(t) != string(apierr.InvalidArgument) {
			t.Fatalf("sync --to another line (draft %v): %d %s", withDraft, r.code, r.stdout)
		}
		if st := e.humOK(dir, "status"); st["base"] != "main@1" {
			t.Fatalf("status after the refused sync: %v", st)
		}
	}
	if ws := e.humOK(dir, "sync", "--to", itoa(seq))["workspace"].(map[string]any); ws["to"] != "main@"+itoa(seq) {
		t.Fatalf("sync --to %d: %v", seq, ws)
	}
	if readFileT(t, filepath.Join(dir, "a.txt")) != "changed\n" {
		t.Fatal("a.txt not updated")
	}
}

// hum write --draft d2 after files were written into d1 writes them into
// d2 too: what went into d1 is not d2's clean side.
func TestWorkspaceE2EWriteRetargetsDraft(t *testing.T) {
	e := startWS(t)
	e.commit(map[string]string{"/ws/a.txt": threeLines, "/ws/b.txt": threeLines})
	tmp := t.TempDir()
	e.humOK(tmp, "checkout", "/ws/", "--dir", "w")
	dir := filepath.Join(tmp, "w")
	writeFileT(t, filepath.Join(dir, "a.txt"), "A1\n")
	d1 := e.humOK(dir, "write", "-m", "a")["draft_id"].(string)
	ctx := context.Background()
	d2, err := e.c.OpenDraft(ctx, client.OpenDraftRequest{Title: "second", Paths: []string{"/ws/"}, Base: "main@1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFileT(t, filepath.Join(dir, "b.txt"), "B1\n")
	out := e.humOK(dir, "write", "--draft", d2.DraftID)
	ws := out["workspace"].(map[string]any)
	if ws["draft_id"] != d2.DraftID || len(ws["written"].([]any)) != 2 {
		t.Fatalf("write --draft %s: %v", d2.DraftID, out)
	}
	noHints := false
	for p, want := range map[string]string{"/ws/a.txt": "A1\n", "/ws/b.txt": "B1\n"} {
		f, err := e.c.ReadFile(ctx, client.ReadFileRequest{Path: p, Ref: "draft/" + d2.DraftID, Hints: &noHints})
		if err != nil || f.Content == nil || *f.Content != want {
			t.Fatalf("%s in %s: %+v %v, want %q", p, d2.DraftID, f, err, want)
		}
	}
	if st := e.humOK(dir, "status"); st["unwritten"].(float64) != 0 || st["draft"].(map[string]any)["draft_id"] != d2.DraftID {
		t.Fatalf("status after the retarget (d1 was %s): %v", d1, st)
	}
}

// hum write in a workspace uploads files over 1 MB as hum write <path>
// does: uploads:check first, and when it said the draft had the content
// but the changes answer BLOB_MISSING, the content is sent and the
// changes posted once more (here a proxy makes uploads:check say no).
func TestWorkspaceE2EWriteUploadCheckIsAdvice(t *testing.T) {
	e := startWS(t)
	e.commit(map[string]string{"/ws/a.txt": threeLines})
	var checks, puts atomic.Int32
	target, _ := url.Parse(e.srv.URL)
	rp := httputil.NewSingleHostReverseProxy(target)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/uploads:check"):
			checks.Add(1)
			var body struct {
				Items []client.UploadProbe `json:"items"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			items := []map[string]any{}
			for _, it := range body.Items {
				items = append(items, map[string]any{"path": it.Path, "sha256": it.SHA256, "need": false})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": items})
			return
		case r.Method == "PUT" && strings.Contains(r.URL.Path, "/uploads/"):
			puts.Add(1)
		}
		rp.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	e.url = proxy.URL

	tmp := t.TempDir()
	e.humOK(tmp, "checkout", "/ws/", "--dir", "w")
	dir := filepath.Join(tmp, "w")
	big := strings.Repeat("fedcba9876543210", 70000) // 1.1 MB
	writeFileT(t, filepath.Join(dir, "big.txt"), big)
	out := e.humOK(dir, "write", "-m", "big", "--idempotency-key", "ws-big-1")
	if checks.Load() != 1 || puts.Load() != 1 {
		t.Fatalf("uploads:check %d times, PUT %d times; want 1 and 1", checks.Load(), puts.Load())
	}
	id := out["draft_id"].(string)
	noHints := false
	f, err := e.c.ReadFile(context.Background(), client.ReadFileRequest{Path: "/ws/big.txt", Ref: "draft/" + id, Hints: &noHints})
	if err != nil || f.Blob != client.BlobOf([]byte(big)) {
		t.Fatalf("big.txt in %s: %+v %v", id, f, err)
	}
}

// hum submit run again after the first one's merge answer was lost (the
// draft is merged, the workspace does not know): it writes nothing and
// moves the workspace onto the merged version instead of DRAFT_CLOSED,
// with the same --idempotency-key (the merge is replayed) or without one.
func TestWorkspaceE2ESubmitAfterLostMergeAnswer(t *testing.T) {
	for _, c := range []struct {
		key  string
		edit bool
	}{{"ws-submit-1", false}, {"", false}, {"", true}} {
		key := c.key
		t.Run(fmt.Sprintf("key=%s,edit=%v", c.key, c.edit), func(t *testing.T) {
			e := startWS(t)
			e.commit(map[string]string{"/ws/a.txt": threeLines})
			var loseMerge atomic.Bool
			target, _ := url.Parse(e.srv.URL)
			rp := httputil.NewSingleHostReverseProxy(target)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/merge") && loseMerge.CompareAndSwap(true, false) {
					rec := httptest.NewRecorder()
					rp.ServeHTTP(rec, r) // merged on the server; the answer is lost
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"INVALID_ARGUMENT","message":"injected lost answer","next":[]}}`))
					return
				}
				rp.ServeHTTP(w, r)
			}))
			defer proxy.Close()
			e.url = proxy.URL

			tmp := t.TempDir()
			e.humOK(tmp, "checkout", "/ws/", "--dir", "w")
			dir := filepath.Join(tmp, "w")
			writeFileT(t, filepath.Join(dir, "a.txt"), "MINE\n")
			args := []string{"submit"}
			if key != "" {
				args = append(args, "--idempotency-key", key)
			}
			loseMerge.Store(true)
			if r := e.hum(dir, args...); r.code == 0 {
				t.Fatalf("submit with a lost merge answer: %s", r.stdout)
			}
			if e.mainFile("/ws/a.txt") != "MINE\n" {
				t.Fatal("the first submit did not merge")
			}
			if c.edit {
				// an edit since then was not in the merged draft: refused,
				// and kept by hum sync for the next submit
				writeFileT(t, filepath.Join(dir, "b.txt"), "B\n")
				if r := e.hum(dir, args...); r.errCode(t) != string(apierr.DraftClosed) {
					t.Fatalf("submit again with an unwritten edit: %d %s", r.code, r.stdout)
				}
				e.humOK(dir, "sync")
				if out := e.humOK(dir, "submit"); out["seq"] != float64(3) || e.mainFile("/ws/b.txt") != "B\n" {
					t.Fatalf("submit after sync: %v", out)
				}
				return
			}
			out := e.humOK(dir, args...)
			ws := out["workspace"].(map[string]any)
			if out["merged"] != true || ws["merged_already"] != true || ws["base"] != "main@2" {
				t.Fatalf("submit again: %v", out)
			}
			st := e.humOK(dir, "status")
			if st["base"] != "main@2" || st["draft"] != nil || len(st["changes"].([]any)) != 0 {
				t.Fatalf("status after the second submit: %v", st)
			}
			// the workspace goes on as after any submit: the next one opens a new draft
			writeFileT(t, filepath.Join(dir, "a.txt"), "MINE2\n")
			e.humOK(dir, "submit")
			if e.mainFile("/ws/a.txt") != "MINE2\n" {
				t.Fatal("the next submit did not merge")
			}
		})
	}
}

// hum checkout that fails half way leaves an empty --dir it was given
// empty again, and removes a directory it made.
func TestWorkspaceE2ECheckoutFailureCleansUp(t *testing.T) {
	e := startWS(t)
	e.commit(map[string]string{"/ws/a.txt": threeLines, "/ws/sub/b.txt": threeLines, "/ws/z.txt": threeLines})
	e.placeHook = func(rel string) error {
		if rel == "z.txt" {
			return errors.New("injected failure")
		}
		return nil
	}
	tmp := t.TempDir()
	empty := filepath.Join(tmp, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if r := e.hum(tmp, "checkout", "/ws/", "--dir", "empty"); r.code == 0 {
		t.Fatalf("checkout that cannot place z.txt: %s", r.stdout)
	}
	if ents, err := os.ReadDir(empty); err != nil || len(ents) != 0 {
		t.Fatalf("the empty directory after a failed checkout: %v %v", ents, err)
	}
	if r := e.hum(tmp, "checkout", "/ws/", "--dir", "made"); r.code == 0 {
		t.Fatalf("checkout that cannot place z.txt: %s", r.stdout)
	}
	if _, err := os.Lstat(filepath.Join(tmp, "made")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the directory checkout made is still there: %v", err)
	}
}

func sameMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
