package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// The real server (not internal/testserver) serves the git bridge and
// webhooks: import a git repo, change it through hum, export it back onto the
// same history as a fast-forward, and deliver webhooks filtered by the hook
// key's paths.
func TestServeGitBridgeAndWebhooks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dsn := freshDB(t)
	addr := freePort(t)
	master := make([]byte, 32)
	_, _ = rand.Read(master)
	envm := map[string]string{
		"HUM_PG_DSN": dsn, "HUM_FS_DIR": t.TempDir(), "HUM_LISTEN": addr,
		"HUM_PUBLIC_URL": "http://" + addr, "HUM_MASTER_KEY": base64.StdEncoding.EncodeToString(master),
		"HUM_LOG_LEVEL": "warn", "HUM_WEBHOOK_ALLOW_HTTP": "true", "HUM_WEBHOOK_ALLOW_INTERNAL": "true", "HUM_GIT_WORKDIR": filepath.Join(t.TempDir(), "not", "yet"),
		"HUM_GIT_COMMITTER_NAME": "hum test", "HUM_GIT_COMMITTER_EMAIL": "hum@example.com",
	}
	var out, errb bytes.Buffer
	if code := run([]string{"bootstrap", "--principal", "user:t", "--author-name", "T", "--author-email", "t@example.com"}, env(envm), &out, &errb); code != 0 {
		t.Fatalf("bootstrap exit %d: %s", code, errb.String())
	}
	lines := strings.Split(out.String(), "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[2]) == "" {
		t.Fatalf("no key in bootstrap output")
	}
	key := strings.TrimSpace(lines[2])
	envm["HUM_KEY"] = key
	if code := run([]string{"repo", "create", "mirror"}, env(envm), &out, &errb); code != 0 {
		t.Fatalf("repo create exit %d: %s", code, errb.String())
	}

	// a git repo with two commits on main
	src := filepath.Join(t.TempDir(), "src")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=A", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=A", "GIT_COMMITTER_EMAIL=a@example.com",
			"GIT_AUTHOR_DATE=2026-12-19T00:00:00Z", "GIT_COMMITTER_DATE=2026-12-19T00:00:00Z")
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	git(t.TempDir(), "init", "-q", "-b", "main", src)
	writeFile(t, filepath.Join(src, "README.md"), "hello\n")
	git(src, "add", "-A")
	git(src, "commit", "-q", "-m", "first")
	writeFile(t, filepath.Join(src, "docs", "a.md"), "a\n")
	git(src, "add", "-A")
	git(src, "commit", "-q", "-m", "second")
	srcHead := git(src, "rev-parse", "HEAD")
	remote := filepath.Join(t.TempDir(), "remote.git")
	git(t.TempDir(), "clone", "-q", "--bare", src, remote)

	cfg, err := LoadConfig(env(envm))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	base := "http://" + addr
	waitReady(t, base)
	defer func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serve returned %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("serve did not stop")
		}
	}()

	call := func(method, path, k string, body any, idem string) (int, []byte) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, base+"/api/v1"+path, rd)
		req.Header.Set("Authorization", "Bearer "+k)
		req.Header.Set("Content-Type", "application/json")
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	job := func(kind string, body map[string]any) map[string]any {
		t.Helper()
		code, b := call("POST", "/"+kind, key, body, kind+"-1")
		if code != http.StatusAccepted {
			t.Fatalf("POST /%s: %d %s", kind, code, b)
		}
		var j struct {
			JobID string `json:"job_id"`
		}
		_ = json.Unmarshal(b, &j)
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			code, b = call("GET", "/"+kind+"/"+j.JobID, key, nil, "")
			var st map[string]any
			_ = json.Unmarshal(b, &st)
			switch st["state"] {
			case "succeeded":
				return st
			case "failed":
				t.Fatalf("%s failed: %s", kind, b)
			}
		}
		t.Fatalf("%s did not finish: %s", kind, b)
		return nil
	}

	// import
	job("imports", map[string]any{"repo": "mirror", "remote_url": src})
	c := client.New(base, key)
	f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: "/mirror/docs/a.md"})
	if err != nil || f.Content == nil || *f.Content != "a\n" {
		t.Fatalf("imported file: %+v %v", f, err)
	}

	// a webhook from a key that only sees /mirror/docs/
	var mu sync.Mutex
	var got []string
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var ev struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		_ = json.Unmarshal(b, &ev)
		if ev.Type == "changeset.merged" {
			mu.Lock()
			got = append(got, string(ev.Data))
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer recv.Close()
	docsAdmin, err := c.IssueKey(ctx, client.IssueKeyRequest{Kind: "service", Principal: "app:docs-hook", Name: "docs hook", AuthorName: "docs hook", AuthorEmail: "hook@example.com",
		Paths: []string{"/mirror/docs/"}, Ops: []string{"read", "admin"}}, "")
	if err != nil {
		t.Fatalf("issue docs key: %v", err)
	}
	if code, b := call("POST", "/webhooks", docsAdmin.Secret, map[string]any{"url": recv.URL, "types": []string{"changeset.merged"}}, "wh-1"); code != http.StatusCreated {
		t.Fatalf("POST /webhooks: %d %s", code, b)
	}

	// change it through hum: one change outside docs/, one inside
	commit := func(path, content string) {
		t.Helper()
		d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "edit " + path, Paths: []string{path}}, "")
		if err != nil {
			t.Fatal(err)
		}
		b64 := base64.StdEncoding.EncodeToString([]byte(content))
		w, err := c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{Changes: []client.Change{{Path: path, Op: "add", ContentB64: &b64}}}, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Merge(ctx, d.DraftID, w.Rev, ""); err != nil {
			t.Fatal(err)
		}
	}
	commit("/mirror/src/x.go", "package x\n")
	commit("/mirror/docs/b.md", "b\n")

	// export onto the same remote: a fast-forward from the source head
	job("exports", map[string]any{"repo": "mirror", "push": true, "remote": remote})
	if n := git(remote, "rev-list", "--count", "main"); n != "4" {
		t.Fatalf("remote has %s commits, want 4", n)
	}
	if p := git(remote, "rev-parse", "main~2"); p != srcHead {
		t.Fatalf("export does not continue the source history: main~2 = %s, source head %s", p, srcHead)
	}
	if s := git(remote, "show", "main:docs/b.md"); s != "b" {
		t.Fatalf("exported docs/b.md = %q", s)
	}

	// the docs-only hook saw the docs change and not the src one. A hook gets
	// events in order, so once the later docs event is in, the src one has
	// been decided.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		mu.Lock()
		seen := append([]string(nil), got...)
		mu.Unlock()
		if len(seen) > 0 || time.Now().After(deadline) {
			if len(seen) != 1 || !strings.Contains(seen[0], "/mirror/docs/b.md") || strings.Contains(seen[0], "/mirror/src/") {
				t.Fatalf("docs-only hook got %d events: %s", len(seen), seen)
			}
			break
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The git bridge gets merge.RetentionMatcher, the matcher the prune job and
// GET /retention use, not its own GlobMatcher default: "docs/**" must not
// cover a file named docs (#131), or export and prune disagree on it.
func TestGitBridgeUsesRetentionMatcher(t *testing.T) {
	m := gitBridgeConfig(Config{}).Matcher
	if _, ok := m.(merge.RetentionMatcher); !ok {
		t.Fatalf("bridge matcher %T, want merge.RetentionMatcher", m)
	}
	set := core.RetentionRuleSet{Rules: []core.RetentionRule{{Ord: 1, Pattern: "docs/**", KeepVersions: 1}}}
	if r := m.Match(set, "docs"); r != nil {
		t.Fatalf("docs/** matched a file named docs: %+v", r)
	}
	if r := m.Match(set, "docs/a.md"); r == nil {
		t.Fatalf("docs/** did not match docs/a.md")
	}
}
