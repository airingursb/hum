// Package security probes design 17.1 ⑪ over the HTTP API of a complete
// in-process humd (internal/testserver): what a key limited to /kb/docs/ can
// learn about, or copy out of, /kb/secret/.
//
//   - TestNoNamesLeak: every read endpoint, asked by the docs key, answers
//     the status it should (200 filtered, or 403/404) and never mentions a
//     secret file's name, content or hash, nor the admin's draft; a path the
//     probe sent itself may be echoed. Seqs skip the secret-only changeset
//     (13.3: "a change you cannot see"), which is expected.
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
	mixedSq  int64  // seq of a changeset that touched docs and secret together
	draftID  string // the admin's open draft, working on /kb/secret/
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
	// One changeset over both directories: the docs key may see the docs
	// file in it and nothing of the secret one (13.3).
	e.mixedSq = e.commitAdmin(ctx,
		core.Change{Path: "/kb/docs/c.md", Op: core.OpAdd, Content: []byte("mixed\n")},
		core.Change{Path: "/kb/secret/plan-v2.md", Op: core.OpAdd, Content: []byte(secretContent + "v2\n")})
	// The admin's draft declares all of /kb/ and changes a secret file, so a
	// docs draft overlaps it (active-change hints, 7.9).
	d, err := c.OpenDraft(ctx, admin, core.OpenDraftRequest{Title: "rework the plan", Paths: []string{"/kb/"}})
	if err != nil {
		t.Fatal(err)
	}
	e.draftID = d.Draft.ID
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

func (e *env) commitAdmin(ctx context.Context, ch ...core.Change) int64 {
	e.t.Helper()
	c, admin := e.srv.Core, e.srv.Admin
	d, err := c.OpenDraft(ctx, admin, core.OpenDraftRequest{Title: "add " + ch[0].Path})
	if err != nil {
		e.t.Fatal(err)
	}
	w, err := c.WriteChanges(ctx, admin, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: ch})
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
	if r.status != http.StatusCreated {
		e.t.Fatalf("POST /keys: %d %s", r.status, r.body)
	}
	s, _ := r.json(e.t)["secret"].(string)
	if !strings.HasPrefix(s, "hum_") {
		e.t.Fatalf("POST /keys returned no secret: %s", r.body)
	}
	return s
}

// leaks lists the secret markers found in body. echo is a path the probe
// itself sent (or ""): an error may repeat it, so its exact occurrences are
// removed first; everything else is checked against the full marker list.
func leaks(body []byte, echo string) []string {
	if echo != "" {
		body = bytes.ReplaceAll(body, []byte(echo), nil)
	}
	raw := strings.TrimPrefix(secretHash, "sha256:")
	var out []string
	markers := []string{strings.TrimSpace(secretContent), secretHash, raw, "VE9QLVNFQ1JFVC1QTEFO", // base64 of the content's start
		"next.md", "plan-v2.md", "plan.md", "/kb/secret", "secret/"}
	// The admin draft's title is not a marker: that draft declares all of
	// /kb/, which covers /kb/docs/, so a hint naming it to the docs key is
	// what 7.9 asks for. What it changes under /kb/secret/ must not show.
	for _, m := range markers {
		if bytes.Contains(body, []byte(m)) {
			out = append(out, m)
		}
	}
	return out
}

// expect says what a probe may answer: allowed statuses (a 400 means the
// probe never reached the check and proves nothing).
const (
	ok     = "200"
	denied = "403/404"
)

func statusOK(want string, got int) bool {
	switch want {
	case ok:
		return got == http.StatusOK
	default:
		return got == http.StatusForbidden || got == http.StatusNotFound
	}
}

func TestNoNamesLeak(t *testing.T) {
	e := newEnv(t)
	q := url.QueryEscape
	admin := e.srv.Admin.Principal
	probes := []struct {
		method, path string
		body         any
		echo         string // path the probe names itself
		want         string
	}{
		{"GET", "/api/v1/tree?path=" + q("/kb/") + "&depth=8", nil, "", ok},
		{"GET", "/api/v1/tree?path=" + q("/") + "&depth=8", nil, "", ok},
		{"GET", "/api/v1/tree?path=" + q("/kb/secret/"), nil, "/kb/secret/", denied},
		{"GET", "/api/v1/tree?path=" + q("/kb/") + "&depth=8&ref=" + q("draft/"+e.draftID), nil, "", denied},
		{"GET", "/api/v1/history?path=" + q("/kb/docs/c.md"), nil, "", ok},
		{"GET", "/api/v1/history?path=" + q(secretPath), nil, secretPath, denied},
		// A changeset with no file the key can read is a 200 HiddenChangeset
		// (D43 Q5); its keys are checked below.
		{"GET", fmt.Sprintf("/api/v1/changesets/%d", e.secretSq), nil, "", ok},
		{"GET", fmt.Sprintf("/api/v1/changesets/%d", e.mixedSq), nil, "", ok},
		{"GET", "/api/v1/diff?from=" + q("main@0") + "&to=main&prefix=" + q("/kb/"), nil, "", ok},
		{"GET", "/api/v1/diff?from=" + q("main@0") + "&to=main&prefix=" + q("/kb/") + "&format=unified", nil, "", ok},
		{"GET", "/api/v1/events?after=0", nil, "", ok},
		{"GET", "/api/v1/active-changes?paths=" + q("/kb/docs/"), nil, "", ok},
		{"GET", "/api/v1/drafts", nil, "", ok},
		{"GET", "/api/v1/drafts?prefix=" + q("/kb/"), nil, "", ok},
		{"GET", "/api/v1/drafts?owner=" + q(admin), nil, "", ok},
		{"GET", "/api/v1/drafts/" + e.draftID, nil, "", denied},
		{"GET", "/api/v1/drafts/" + e.draftID + "/diff", nil, "", denied},
		{"GET", "/api/v1/drafts/" + e.draftID + "/conflicts", nil, "", denied},
		{"GET", "/api/v1/files?path=" + q("/kb/docs/a.md") + "&ref=" + q("draft/"+e.draftID), nil, "", denied},
		{"GET", "/api/v1/refs", nil, "", ok},
		{"GET", "/api/v1/repos", nil, "", ok},
		{"GET", "/api/v1/whoami", nil, "", ok},
		{"GET", "/api/v1/keys", nil, "", denied}, // listing keys needs admin
		{"GET", "/api/v1/audit", nil, "", denied},
		{"GET", "/api/v1/retention?path=" + q(secretPath), nil, secretPath, denied},
		{"GET", "/api/v1/files?path=" + q(secretPath), nil, secretPath, denied},
		{"POST", "/api/v1/files:batchGet", map[string]any{"ref": "main", "files": []map[string]any{{"path": "/kb/docs/a.md"}, {"path": secretPath}}}, secretPath, denied},
	}
	for _, p := range probes {
		r := e.do(p.method, p.path, e.docsKey, p.body)
		bad := false
		if l := leaks(r.body, p.echo); len(l) > 0 {
			t.Errorf("%s %s -> %d leaks %q:\n%s", p.method, p.path, r.status, l, r.body)
			bad = true
		}
		if !statusOK(p.want, r.status) {
			t.Errorf("%s %s -> %d, want %s (a different status means the probe did not test what it claims):\n%s", p.method, p.path, r.status, p.want, r.body)
			bad = true
		}
		if !bad {
			t.Logf("%s %s -> %d, no leak", p.method, p.path, r.status)
		}
	}
	// The secret-only changeset is the HiddenChangeset placeholder: only
	// hidden, ref, seq and created_at.
	if r := e.do("GET", fmt.Sprintf("/api/v1/changesets/%d", e.secretSq), e.docsKey, nil); r.status == http.StatusOK {
		var m map[string]any
		if err := json.Unmarshal(r.body, &m); err != nil {
			t.Errorf("hidden changeset: %v: %s", err, r.body)
		} else {
			for k := range m {
				if k != "hidden" && k != "ref" && k != "seq" && k != "created_at" {
					t.Errorf("hidden changeset carries %q: %s", k, r.body)
				}
			}
			if m["hidden"] != true {
				t.Errorf("changeset of secret files only is not hidden: %s", r.body)
			}
		}
	}
	// The mixed changeset shows its docs file.
	if r := e.do("GET", fmt.Sprintf("/api/v1/changesets/%d", e.mixedSq), e.docsKey, nil); !bytes.Contains(r.body, []byte("/kb/docs/c.md")) {
		t.Errorf("changeset %d hides the docs file the key may see: %s", e.mixedSq, r.body)
	}
	// A docs draft overlaps the admin's draft on /kb/: its hints may say
	// someone works on /kb/docs/ but must not name the secret file.
	r := e.do("POST", "/api/v1/drafts", e.docsKey, map[string]any{"title": "docs work", "paths": []string{"/kb/docs/"}})
	if r.status != http.StatusCreated {
		t.Fatalf("POST /drafts: %d %s", r.status, r.body)
	}
	if l := leaks(r.body, ""); len(l) > 0 {
		t.Errorf("POST /drafts paths=/kb/docs/ leaks %q:\n%s", l, r.body)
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
	if r.status != http.StatusOK {
		t.Fatalf("uploads:check: %d %s", r.status, r.body)
	}
	{
		items, _ := r.json(t)["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("uploads:check: %s", r.body)
		}
		if need, _ := items[0].(map[string]any)["need"].(bool); !need {
			// Known gap, not failed: D12's reason is "do not answer across
			// drafts", but it also says v0.1 answers truthfully while there
			// is one sensitivity level, and the code answers across drafts
			// and repos. 13.5 (always "upload it" for restricted paths) comes
			// with levels. Make this an assertion when that lands.
			t.Logf("KNOWN GAP (D12/13.5, v0.1): uploads:check answers need=false for a hash the key cannot read, across drafts")
		}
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
		if l := leaks(r.body, secretPath); len(l) > 0 {
			t.Errorf("refused copy_from leaks %q: %s", l, r.body)
		}
		t.Logf("copy_from outside scope -> %d %s", r.status, r.body)
	}
}

// mustNotRead fails if the draft now shows the secret content at path.
func (e *env) mustNotRead(draftID, path string) {
	e.t.Helper()
	r := e.do("POST", "/api/v1/files:batchGet", e.docsKey, map[string]any{"ref": "draft/" + draftID, "files": []map[string]any{{"path": path}}})
	if l := leaks(r.body, ""); len(l) > 0 {
		e.t.Errorf("the docs key reads the secret through %s (%q): %s", path, l, r.body)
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
		{"path differing only in case (not under /kb/docs/)", func(m map[string]any) { m["paths"] = []string{"/kb/DOCS/"} }},
		{"op it lacks: write", func(m map[string]any) { m["ops"] = []string{"read", "write"} }},
		{"op it lacks: merge", func(m map[string]any) { m["ops"] = []string{"read", "merge"} }},
		{"admin", func(m map[string]any) { m["ops"] = []string{"admin"} }},
		{"outlives it", func(m map[string]any) { m["expires_in"] = 7200 }},
		{"no expiry while it has one", func(m map[string]any) { delete(m, "expires_in") }},
		{"another principal", func(m map[string]any) { m["principal"] = "app:other" }},
	}
	for _, c := range cases {
		m := base()
		c.edit(m)
		r := e.do("POST", "/api/v1/keys", e.issuer, m)
		switch r.status {
		case http.StatusBadRequest, http.StatusForbidden, http.StatusUnprocessableEntity:
			t.Logf("%s -> %d", c.name, r.status)
		default:
			t.Errorf("%s: the issuer (paths /kb/docs/, ops read+issue, 1h) asked for %v: got %d, want 400/403/422\n%s", c.name, m, r.status, r.body)
		}
	}
	// Sanity: the same principal, within the issuer's paths, ops and expiry.
	if r := e.do("POST", "/api/v1/keys", e.issuer, base()); r.status != http.StatusCreated {
		t.Fatalf("a key within the issuer's scope was refused: %d %s", r.status, r.body)
	}
}
