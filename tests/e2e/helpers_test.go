package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/core"
)

var runID = func() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}()

func ctxT() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 2*time.Minute)
}

// repoName is unique per row and run, so rows can rerun against one server.
func repoName(n int) string { return fmt.Sprintf("r%02d-%s", n, runID) }

func (e *env) client(key string) *client.Client {
	c := client.New(e.url, key)
	c.HTTP = &http.Client{Timeout: 30 * time.Second}
	return c
}

// ---------- the hum binary ----------

type cliResult struct {
	exit   int
	stdout []byte
	stderr []byte
	obj    map[string]any // stdout parsed as one JSON object, nil if it is not
}

func (c cliResult) String() string {
	return fmt.Sprintf("exit %d, stdout %s, stderr %s", c.exit, bytes.TrimSpace(c.stdout), bytes.TrimSpace(c.stderr))
}

// errCode is error.code of a failed command's JSON output.
func (c cliResult) errCode() string {
	if e, ok := c.obj["error"].(map[string]any); ok {
		s, _ := e["code"].(string)
		return s
	}
	return ""
}

// humEnv is the environment of a hum process: server and key from the
// environment, no config file of the person running the tests.
func (e *env) humEnv(key string) []string {
	return append(os.Environ(), "HUM_SERVER="+e.url, "HUM_KEY="+key, "HOME="+e.tmp, "HUM_CONFIG="+e.tmp+"/no-config.yaml")
}

// hum runs the hum binary; stdin may be nil.
func (e *env) hum(r *R, key string, stdin []byte, args ...string) cliResult {
	r.Helper()
	ctx, cancel := ctxT()
	defer cancel()
	cmd := exec.CommandContext(ctx, e.humBin, args...)
	cmd.Env = e.humEnv(key)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := cliResult{stdout: out.Bytes(), stderr: errb.Bytes()}
	if ee, ok := err.(*exec.ExitError); ok {
		res.exit = ee.ExitCode()
	} else if err != nil {
		r.Fatalf("run hum %s: %v", strings.Join(args, " "), err)
	}
	var obj map[string]any
	if json.Unmarshal(bytes.TrimSpace(res.stdout), &obj) == nil {
		res.obj = obj
	}
	r.Logf("$ hum %s -> %s", strings.Join(args, " "), res)
	return res
}

// humOK runs hum and fails the row unless it exits 0 with {"ok": true}.
func (e *env) humOK(r *R, key string, stdin []byte, args ...string) cliResult {
	r.Helper()
	res := e.hum(r, key, stdin, args...)
	if res.exit != 0 || res.obj == nil || res.obj["ok"] != true {
		r.Fatalf("hum %s: %s", strings.Join(args, " "), res)
	}
	return res
}

// commandMissing reports whether the CLI does not know the command.
func commandMissing(res cliResult) bool {
	return res.exit == apierr.ExitUsage && strings.Contains(string(res.stdout)+string(res.stderr), "unknown command")
}

// ---------- raw HTTP, for endpoints internal/client does not wrap ----------

type resp struct {
	status int
	hdr    http.Header
	body   []byte
}

func (x resp) errCode() string {
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(x.body, &env)
	return env.Error.Code
}

// routeMissing: humd answers an unknown route with 404 NOT_FOUND "no such
// endpoint" (internal/api).
func (x resp) routeMissing() bool {
	return x.status == http.StatusNotFound && x.errCode() == string(apierr.NotFound) &&
		bytes.Contains(x.body, []byte("no such endpoint"))
}

func (e *env) do(r *R, method, path, key string, body any, idemKey string) resp {
	r.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			r.Fatalf("encode body: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := ctxT()
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.url+path, rd)
	if err != nil {
		r.Fatalf("request %s %s: %v", method, path, err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	r.Logf("%s %s -> %d %s", method, path, res.StatusCode, bytes.TrimSpace(b))
	return resp{status: res.StatusCode, hdr: res.Header, body: b}
}

func decode(r *R, b []byte, v any) {
	r.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		r.Fatalf("decode %s: %v", b, err)
	}
}

// ---------- setup through the API ----------

// createRepo makes /<name>/ with POST /repos. While that route is missing
// (internal/api has no repo endpoints yet) the in-process server falls back
// to core.CreateRepo; an external server cannot, so the row is skipped.
// It returns whether the route was there.
func (e *env) createRepo(r *R, name string) bool {
	r.Helper()
	x := e.do(r, http.MethodPost, "/api/v1/repos", e.adminKey, map[string]any{"name": name}, "repo-"+name)
	switch {
	case x.status == http.StatusCreated:
		return true
	case x.routeMissing():
		if e.srv == nil {
			r.Skipf("POST /repos is not served (internal/api, PR #7), so a repo cannot be made on an external server")
		}
		e.setupGap("POST /repos is not served by internal/api (PR #7): repos are made with core.CreateRepo in-process")
		ctx, cancel := ctxT()
		defer cancel()
		if _, err := e.srv.Core.CreateRepo(ctx, e.srv.Admin, core.CreateRepoRequest{Name: name}); err != nil {
			r.Fatalf("core.CreateRepo %s: %v", name, err)
		}
		return false
	default:
		r.Fatalf("POST /repos %s: HTTP %d %s", name, x.status, x.body)
		return false
	}
}

type issuedKey struct {
	Key struct {
		KeyID     string   `json:"key_id"`
		Kind      string   `json:"kind"`
		Principal string   `json:"principal"`
		Paths     []string `json:"paths"`
		Ops       []string `json:"ops"`
	} `json:"key"`
	Secret string `json:"secret"`
}

// issueKey issues a service key under the admin key with POST /keys.
func (e *env) issueKey(r *R, name string, paths, ops []string) issuedKey {
	r.Helper()
	x := e.do(r, http.MethodPost, "/api/v1/keys", e.adminKey, map[string]any{
		"name": name, "kind": "service", "principal": "app:" + name,
		"author_name": name, "author_email": name + "@example.com",
		"paths": paths, "ops": ops,
	}, "key-"+name+"-"+runID)
	if x.status != http.StatusCreated && x.status != http.StatusOK {
		r.Fatalf("POST /keys %s: HTTP %d %s", name, x.status, x.body)
	}
	var k issuedKey
	decode(r, x.body, &k)
	if !strings.HasPrefix(k.Secret, "hum_") {
		r.Fatalf("POST /keys returned no secret: %s", x.body)
	}
	return k
}

// writerKey is a key that may read, write and merge under /<repo>/.
func (e *env) writerKey(r *R, repo string) string {
	r.Helper()
	return e.issueKey(r, "w-"+repo, []string{"/" + repo + "/"}, []string{"read", "write", "merge"}).Secret
}

// mainSeq is the head of main from GET /refs.
func (e *env) mainSeq(r *R) int64 {
	r.Helper()
	x := e.do(r, http.MethodGet, "/api/v1/refs", e.adminKey, nil, "")
	if x.status != http.StatusOK {
		r.Fatalf("GET /refs: HTTP %d %s", x.status, x.body)
	}
	var refs struct {
		Refs []struct {
			Name    string `json:"name"`
			HeadSeq int64  `json:"head_seq"`
		} `json:"refs"`
	}
	decode(r, x.body, &refs)
	for _, rf := range refs.Refs {
		if rf.Name == "main" {
			return rf.HeadSeq
		}
	}
	r.Fatalf("GET /refs has no main: %s", x.body)
	return 0
}

// put writes content into a draft as one revision, as `hum write` does:
// modify when the draft view has the file, else add.
func put(r *R, c *client.Client, draftID string, files map[string]string) *client.RevisionResult {
	r.Helper()
	ctx, cancel := ctxT()
	defer cancel()
	d, err := c.GetDraft(ctx, draftID)
	if err != nil {
		r.Fatalf("get draft %s: %v", draftID, err)
	}
	var changes []client.Change
	for _, p := range sortedKeys(files) {
		ch := client.Change{Path: p, Op: "add", ContentB64: client.InlineContent([]byte(files[p]))}
		no := false
		f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: p, Ref: "draft/" + draftID, Hints: &no})
		if ce, ok := client.AsError(err); err != nil && !(ok && ce.Code == apierr.NotFound) {
			r.Fatalf("read %s in draft: %v", p, err)
		}
		if err == nil && f.Exists {
			b := f.Blob
			ch.Op, ch.BaseBlob = "modify", &b
		}
		changes = append(changes, ch)
	}
	res, err := c.WriteChanges(ctx, draftID, client.ChangesRequest{ExpectedRev: d.Rev, Changes: changes}, "")
	if err != nil {
		r.Fatalf("write %v to %s: %v", sortedKeys(files), draftID, err)
	}
	return res
}

// commit opens a draft on /<repo>/, writes files and merges it; it returns
// the new main seq. Used to set rows up; the rows that test this path use
// the CLI instead.
func commit(r *R, c *client.Client, repo, title string, files map[string]string) int64 {
	r.Helper()
	ctx, cancel := ctxT()
	defer cancel()
	d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: title, Paths: []string{"/" + repo + "/"}}, "")
	if err != nil {
		r.Fatalf("open draft %q: %v", title, err)
	}
	w := put(r, c, d.DraftID, files)
	m, err := c.Merge(ctx, d.DraftID, w.Rev, "")
	if err != nil {
		r.Fatalf("merge %q: %v", title, err)
	}
	return m.Seq
}

func readMain(r *R, c *client.Client, path, ref string) string {
	r.Helper()
	ctx, cancel := ctxT()
	defer cancel()
	no := false
	f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: path, Ref: ref, Hints: &no})
	if err != nil {
		r.Fatalf("read %s at %q: %v", path, ref, err)
	}
	if f.Content == nil {
		r.Fatalf("read %s at %q: no inline content: %s", path, ref, f.Raw)
	}
	return *f.Content
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// str digs a string out of a decoded JSON object: str(m, "a", "b").
func str(m map[string]any, keys ...string) string {
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = mm[k]
	}
	switch v := cur.(type) {
	case string:
		return v
	case float64:
		return fmt.Sprint(int64(v))
	case bool:
		return fmt.Sprint(v)
	case nil:
		return ""
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func lines(n int, prefix string) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "%s line %d\n", prefix, i)
	}
	return b.String()
}
