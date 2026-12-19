// Package security probes design 17.1 ⑪ over the HTTP API of a complete
// in-process humd (internal/testserver): what a key limited to /kb/docs/ can
// learn about, or copy out of, /kb/secret/.
//
//   - TestNoNamesLeak: every read endpoint, asked by the docs key, must not
//     mention the secret file's name, content or content hash (unless the
//     probe itself named the secret path, which then may be echoed back).
//   - TestNoContentByHash: knowing the secret content's sha256 must not let
//     the docs key learn that it exists (uploads:check) or attach it to a
//     path it may write (new_blob without uploading, copy_from).
//   - TestKeysCannotWiden: a key with the issue op cannot issue a key wider
//     than itself in paths, ops or expiry.
//
// Needs HUM_TEST_PG_DSN; skipped without it.
package security

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/testserver"
)

const (
	secretPath    = "/kb/secret/plan.md"
	secretContent = "TOP-SECRET-PLAN-7f3a\n"
)

// secretHash is the content's hash as the API writes it.
var secretHash = func() string { h := sha256.Sum256([]byte(secretContent)); return "sha256:" + hex.EncodeToString(h[:]) }()

type env struct {
	t        *testing.T
	srv      *testserver.Server
	docsKey  string // read, write, merge under /kb/docs/
	issuer   string // read, issue under /kb/docs/
	secretSq int64  // seq of the changeset that added the secret
	n        atomic.Int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	srv, err := testserver.Start(ctx, testserver.Options{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	e := &env{t: t, srv: srv}

	// Content, written as admin through core: a public file, the secret, and
	// an open admin draft that is still working on /kb/secret/ (for the
	// active-change hints).
	c, admin := srv.Core, srv.Admin
	if _, err := c.CreateRepo(ctx, admin, core.CreateRepoRequest{Name: "kb"}); err != nil {
		t.Fatal(err)
	}
	e.commitAdmin(ctx, core.Change{Path: "/kb/docs/a.md", Op: core.OpAdd, Content: []byte("public\n")})
	e.secretSq = e.commitAdmin(ctx, core.Change{Path: secretPath, Op: core.OpAdd, Content: []byte(secretContent)})
	e.commitAdmin(ctx, core.Change{Path: "/kb/docs/b.md", Op: core.OpAdd, Content: []byte("after\n")})
	d, err := c.OpenDraft(ctx, admin, core.OpenDraftRequest{Title: "rework the plan", Paths: []string{"/kb/secret/"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.WriteChanges(ctx, admin, core.WriteChangesRequest{DraftID: d.Draft.ID,
		Changes: []core.Change{{Path: "/kb/secret/next.md", Op: core.OpAdd, Content: []byte("draft\n")}}}); err != nil {
		t.Fatal(err)
	}

	e.docsKey = e.issue(srv.AdminKey, map[string]any{"name": "docs", "kind": "service", "principal": "app:docs",
		"author_name": "docs", "author_email": "docs@example.com", "paths": []string{"/kb/docs/"}, "ops": []string{"read", "write", "merge"}})
	e.issuer = e.issue(srv.AdminKey, map[string]any{"name": "issuer", "kind": "service", "principal": "app:issuer",
		"author_name": "issuer", "author_email": "issuer@example.com", "paths": []string{"/kb/docs/"}, "ops": []string{"read", "issue"},
		"expires_in": 3600})
	return e
}

func (e *env) commitAdmin(ctx context.Context, ch core.Change) int64 {
	e.t.Helper()
	c, admin := e.srv.Core, e.srv.Admin
	d, err := c.OpenDraft(ctx, admin, core.OpenDraftRequest{Title: "add " + ch.Path})
	if err != nil {
		e.t.Fatal(err)
	}
	w, err := c.WriteChanges(ctx, admin, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{ch}})
	if err != nil {
		e.t.Fatal(err)
	}
	m, err := c.Merge(ctx, admin, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	if err != nil {
		e.t.Fatal(err)
	}
	return m.Seq
}

type resp struct {
	status int
	body   []byte
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
	return m
}

func (e *env) do(method, path, key string, body any) resp {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		req.Header.Set("Idempotency-Key", fmt.Sprintf("sec-%d", e.n.Add(1)))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{status: res.StatusCode, body: b}
}

func (e *env) issue(by string, req map[string]any) string {
	e.t.Helper()
	r := e.do(http.MethodPost, "/api/v1/keys", by, req)
	if r.status != http.StatusCreated && r.status != http.StatusOK {
		e.t.Fatalf("POST /keys: %d %s", r.status, r.body)
	}
	s, _ := r.json(e.t)["secret"].(string)
	if !strings.HasPrefix(s, "hum_") {
		e.t.Fatalf("POST /keys returned no secret: %s", r.body)
	}
	return s
}

// leaks lists the secret markers found in body. named = the probe itself
// named the secret path, so an error may echo that path back; the content,
// its hash and the other names under /kb/secret/ still may not appear.
func leaks(body []byte, named bool) []string {
	var out []string
	markers := []string{strings.TrimSpace(secretContent), secretHash, "next.md", "rework the plan"}
	if !named {
		markers = append(markers, "/kb/secret", "secret/", "plan.md")
	}
	for _, m := range markers {
		if bytes.Contains(body, []byte(m)) {
			out = append(out, m)
		}
	}
	return out
}

func TestNoNamesLeak(t *testing.T) {
	e := newEnv(t)
	q := url.QueryEscape
	probes := []struct {
		method, path string
		body         any
		named        bool
	}{
		{"GET", "/api/v1/tree?path=" + q("/kb/") + "&depth=8", nil, false},
		{"GET", "/api/v1/tree?path=" + q("/") + "&depth=8", nil, false},
		{"GET", "/api/v1/tree?path=" + q("/kb/secret/"), nil, true},
		{"GET", "/api/v1/history?path=" + q("/kb/"), nil, false},
		{"GET", "/api/v1/history?path=" + q(secretPath), nil, true},
		{"GET", fmt.Sprintf("/api/v1/changesets/%d", e.secretSq), nil, false},
		{"GET", "/api/v1/diff?from=" + q("main@0") + "&to=main&prefix=" + q("/kb/"), nil, false},
		{"GET", "/api/v1/diff?from=" + q("main@0") + "&to=main&prefix=" + q("/kb/") + "&format=unified", nil, false},
		{"GET", "/api/v1/events?after=0", nil, false},
		{"GET", "/api/v1/active-changes?paths=" + q("/kb/"), nil, false},
		{"GET", "/api/v1/drafts", nil, false},
		{"GET", "/api/v1/drafts?prefix=" + q("/kb/"), nil, false},
		{"GET", "/api/v1/refs", nil, false},
		{"GET", "/api/v1/repos", nil, false},
		{"GET", "/api/v1/whoami", nil, false},
		{"GET", "/api/v1/audit", nil, false},
		{"GET", "/api/v1/files?path=" + q(secretPath), nil, true},
		{"POST", "/api/v1/files:batchGet", map[string]any{"ref": "main", "files": []map[string]any{{"path": "/kb/docs/a.md"}, {"path": secretPath}}}, true},
	}
	for _, p := range probes {
		r := e.do(p.method, p.path, e.docsKey, p.body)
		if l := leaks(r.body, p.named); len(l) > 0 {
			t.Errorf("%s %s -> %d leaks %q:\n%s", p.method, p.path, r.status, l, r.body)
		} else {
			t.Logf("%s %s -> %d, no leak", p.method, p.path, r.status)
		}
	}
	// Opening a draft next to the admin's: the hints must not name it.
	r := e.do("POST", "/api/v1/drafts", e.docsKey, map[string]any{"title": "docs work", "paths": []string{"/kb/"}})
	if l := leaks(r.body, false); len(l) > 0 {
		t.Errorf("POST /drafts paths=/kb/ -> %d leaks %q:\n%s", r.status, l, r.body)
	}
}

func TestNoContentByHash(t *testing.T) {
	e := newEnv(t)
	r := e.do("POST", "/api/v1/drafts", e.docsKey, map[string]any{"title": "probe", "paths": []string{"/kb/docs/"}})
	if r.status != http.StatusCreated && r.status != http.StatusOK {
		t.Fatalf("open draft: %d %s", r.status, r.body)
	}
	id, _ := r.json(t)["draft_id"].(string)
	size := len(secretContent)

	// 1. The upload probe must not tell the docs key that this content
	// already exists somewhere it cannot read (13.5).
	r = e.do("POST", "/api/v1/drafts/"+id+"/uploads:check", e.docsKey,
		map[string]any{"items": []map[string]any{{"path": "/kb/docs/x.md", "sha256": secretHash, "size": size}}})
	if r.status == http.StatusOK {
		items, _ := r.json(t)["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("uploads:check: %s", r.body)
		}
		if need, _ := items[0].(map[string]any)["need"].(bool); !need {
			// Known for v0.1: D12 has check answer truthfully while there is
			// one sensitivity level; 13.5 (always "upload it" for restricted
			// paths) comes with levels in v0.2. Recorded, not failed.
			t.Logf("KNOWN (D12, v0.1): uploads:check says the secret's hash need not be uploaded, so the docs key learns it exists")
		}
	} else {
		t.Logf("uploads:check -> %d %s", r.status, r.body)
	}

	// 2. Attaching the secret's hash without uploading it must fail.
	rev := 0
	r = e.do("POST", "/api/v1/drafts/"+id+"/changes", e.docsKey, map[string]any{"expected_rev": rev,
		"changes": []map[string]any{{"path": "/kb/docs/x.md", "op": "add", "new_blob": secretHash}}})
	if r.status < 400 {
		t.Errorf("write by the secret's hash, never uploaded, was accepted: %d %s", r.status, r.body)
		rev++
		e.mustNotRead(id, "/kb/docs/x.md")
	} else {
		t.Logf("new_blob without upload -> %d %s", r.status, r.body)
	}

	// 3. copy_from a path outside the key's scope must fail.
	r = e.do("POST", "/api/v1/drafts/"+id+"/changes", e.docsKey, map[string]any{"expected_rev": rev,
		"changes": []map[string]any{{"path": "/kb/docs/y.md", "op": "add", "copy_from": map[string]any{"path": secretPath, "version": "main"}}}})
	if r.status < 400 {
		t.Errorf("copy_from %s into /kb/docs/ was accepted: %d %s", secretPath, r.status, r.body)
		e.mustNotRead(id, "/kb/docs/y.md")
	} else {
		if l := leaks(r.body, true); len(l) > 0 {
			t.Errorf("refused copy_from leaks %q: %s", l, r.body)
		}
		t.Logf("copy_from outside scope -> %d %s", r.status, r.body)
	}
}

// mustNotRead fails if the draft now shows the secret content at path.
func (e *env) mustNotRead(draftID, path string) {
	e.t.Helper()
	r := e.do("POST", "/api/v1/files:batchGet", e.docsKey, map[string]any{"ref": "draft/" + draftID, "files": []map[string]any{{"path": path}}})
	if bytes.Contains(r.body, []byte(strings.TrimSpace(secretContent))) || bytes.Contains(r.body, []byte("VE9QLVNFQ1JFVC1QTEFOLTdmM2EK")) {
		e.t.Errorf("the docs key reads the secret through %s: %s", path, r.body)
	}
}

func TestKeysCannotWiden(t *testing.T) {
	e := newEnv(t)
	base := func() map[string]any {
		return map[string]any{"name": "child", "kind": "service", "principal": "app:issuer",
			"author_name": "child", "author_email": "child@example.com", "paths": []string{"/kb/docs/"}, "ops": []string{"read"}, "expires_in": 600}
	}
	cases := []struct {
		name string
		edit func(m map[string]any)
	}{
		{"wider path", func(m map[string]any) { m["paths"] = []string{"/kb/"} }},
		{"sibling path", func(m map[string]any) { m["paths"] = []string{"/kb/secret/"} }},
		{"path climbing out", func(m map[string]any) { m["paths"] = []string{"/kb/docs/../secret/"} }},
		{"case variant", func(m map[string]any) { m["paths"] = []string{"/kb/DOCS/"} }},
		{"op it lacks", func(m map[string]any) { m["ops"] = []string{"read", "write"} }},
		{"admin", func(m map[string]any) { m["ops"] = []string{"admin"} }},
		{"outlives it", func(m map[string]any) { m["expires_in"] = 7200 }},
	}
	for _, c := range cases {
		m := base()
		c.edit(m)
		r := e.do("POST", "/api/v1/keys", e.issuer, m)
		if r.status < 400 {
			t.Errorf("%s: the issuer (paths /kb/docs/, ops read+issue, 1h) issued %v: %d %s", c.name, m, r.status, r.body)
		} else {
			t.Logf("%s -> %d", c.name, r.status)
		}
	}
	// Sanity: the narrow request itself is allowed.
	if r := e.do("POST", "/api/v1/keys", e.issuer, base()); r.status >= 400 {
		t.Fatalf("a key within the issuer's scope was refused: %d %s", r.status, r.body)
	}
}
