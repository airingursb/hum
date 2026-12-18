package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// Row 1: self-hosted deploy. 19.7: `docker compose up` on an empty machine
// brings up humd, PG and MinIO and the health checks pass.
func TestRow01Deploy(t *testing.T) {
	r := row(t, 1, "deploy: humd, PG and object store up, health checks pass")
	h := E.do(r, http.MethodGet, "/healthz", "", nil, "")
	var hb struct {
		Status string `json:"status"`
	}
	if h.status != http.StatusOK || json.Unmarshal(h.body, &hb) != nil || hb.Status != "ok" {
		r.Fatalf("GET /healthz: HTTP %d %s", h.status, h.body)
	}
	r.ok("GET /healthz ok")
	rd := E.do(r, http.MethodGet, "/readyz", "", nil, "")
	var rb struct {
		Status      string `json:"status"`
		PG          string `json:"pg"`
		ObjectStore string `json:"object_store"`
	}
	if rd.status != http.StatusOK || json.Unmarshal(rd.body, &rb) != nil || rb.Status != "ok" || rb.PG != "ok" || rb.ObjectStore != "ok" {
		r.Fatalf("GET /readyz: HTTP %d %s", rd.status, rd.body)
	}
	r.ok("GET /readyz ok (pg ok, object store ok)")
	if E.srv != nil {
		r.gap("docker compose up with humd, PG and MinIO (issue #26; cmd/humd is issue #23): only the in-process server was checked")
	}
	r.finish()
}

// Row 2: issue keys and create repos. 19.7: `hum key create --paths docs/
// --can-merge=false`; `hum repo create`.
func TestRow02KeysAndRepos(t *testing.T) {
	r := row(t, 2, "issue keys and create repos")
	repo := repoName(2)
	if E.createRepo(r, repo) {
		r.ok("POST /repos made /%s/", repo)
	} else {
		r.ok("core.CreateRepo made /%s/", repo)
		r.gap("POST /repos route (internal/api, PR #7)")
	}

	docs := "/" + repo + "/docs/"
	k := E.issueKey(r, "docs-only-"+repo, []string{docs}, []string{"read", "write"})
	if !slices.Equal(k.Key.Paths, []string{docs}) || slices.Contains(k.Key.Ops, "merge") {
		r.Fatalf("POST /keys returned paths %v ops %v, want [%s] without merge", k.Key.Paths, k.Key.Ops, docs)
	}
	who := E.humOK(r, k.Secret, nil, "whoami")
	var key client.Key
	decode(r, who.stdout, &key)
	if key.KeyID != k.Key.KeyID || !slices.Equal(key.Paths, []string{docs}) || slices.Contains(key.Ops, "merge") {
		r.Fatalf("hum whoami with the new key: %s", who.stdout)
	}
	r.ok("POST /keys issued a docs/-only key without merge; hum whoami shows it")

	// can-merge=false holds: the key can write a draft but not merge it.
	opened := E.humOK(r, k.Secret, nil, "draft", "new", "docs edit", "--paths", docs)
	id := str(opened.obj, "draft_id")
	E.humOK(r, k.Secret, []byte("hello\n"), "write", docs+"a.md", "--draft", id)
	sub := E.hum(r, k.Secret, nil, "submit", id)
	if sub.exit == 0 || sub.errCode() != string(apierr.MergeNotAllowed) {
		r.Fatalf("hum submit with a key without merge: %s, want MERGE_NOT_ALLOWED", sub)
	}
	r.ok("a key without merge gets MERGE_NOT_ALLOWED on submit")

	if res := E.hum(r, E.adminKey, nil, "key", "create", "--paths", docs, "--can-merge=false"); commandMissing(res) {
		r.gap("`hum key create` (CLI, PR #5)")
	} else if res.exit != 0 {
		r.Fatalf("hum key create: %s", res)
	}
	if res := E.hum(r, E.adminKey, nil, "repo", "create", repoName(2)+"-cli"); commandMissing(res) {
		r.gap("`hum repo create` (CLI, PR #5)")
	} else if res.exit != 0 {
		r.Fatalf("hum repo create: %s", res)
	}
	r.finish()
}

// Row 4: reads. 19.7: `hum ls`, `hum cat path --lines 10-40`, `hum log
// path`, reading by version.
func TestRow04Read(t *testing.T) {
	r := row(t, 4, "read: ls, cat --lines, log, read by version")
	repo := repoName(4)
	E.createRepo(r, repo)
	c := E.client(E.writerKey(r, repo))
	doc := "/" + repo + "/docs/guide.md"
	v1 := lines(50, "v1")
	seq1 := commit(r, c, repo, "add guide", map[string]string{doc: v1, "/" + repo + "/src/main.go": "package main\n"})
	v2 := strings.Replace(v1, "v1 line 20\n", "v2 line 20\n", 1)
	seq2 := commit(r, c, repo, "edit guide", map[string]string{doc: v2})
	key := c.Key

	ls := E.humOK(r, key, nil, "ls", "/"+repo+"/")
	var tree client.TreeResponse
	decode(r, ls.stdout, &tree)
	var names []string
	for _, e := range tree.Entries {
		names = append(names, e.Name+":"+e.Type)
	}
	if !slices.Contains(names, "docs:dir") || !slices.Contains(names, "src:dir") {
		r.Fatalf("hum ls /%s/: entries %v, want docs and src dirs", repo, names)
	}
	r.ok("hum ls lists docs/ and src/")

	cat := E.humOK(r, key, nil, "cat", doc, "--lines", "10-40")
	var f client.FileResponse
	decode(r, cat.stdout, &f)
	want := strings.Join(strings.SplitAfter(v2, "\n")[9:40], "")
	if len(f.Ranges) != 1 || f.Ranges[0].From != 10 || f.Ranges[0].To != 40 || f.Ranges[0].Text != want {
		r.Fatalf("hum cat --lines 10-40: ranges %+v, want lines 10-40 of the current file", f.Ranges)
	}
	if f.TotalLines == nil || *f.TotalLines != 50 {
		r.Fatalf("hum cat --lines: total_lines %v, want 50", f.TotalLines)
	}
	r.ok("hum cat --lines 10-40 returns exactly those lines")

	old := E.humOK(r, key, nil, "cat", doc, "--ref", fmt.Sprintf("main@%d", seq1))
	var fo client.FileResponse
	decode(r, old.stdout, &fo)
	if fo.Content == nil || *fo.Content != v1 || fo.Seq != seq1 {
		r.Fatalf("hum cat --ref main@%d: seq %d, content matches v1: %v", seq1, fo.Seq, fo.Content != nil && *fo.Content == v1)
	}
	r.ok("hum cat --ref main@%d reads the old version", seq1)

	batch := E.humOK(r, key, nil, "cat", doc, "/"+repo+"/src/main.go", "/"+repo+"/missing.txt")
	var bg client.BatchGetResponse
	decode(r, batch.stdout, &bg)
	if len(bg.Files) != 3 || !bg.Files[0].Exists || !bg.Files[1].Exists || bg.Files[2].Exists {
		r.Fatalf("hum cat of three paths (files:batchGet): %s", batch.stdout)
	}
	r.ok("hum cat of several paths uses files:batchGet")

	ctx, cancel := ctxT()
	defer cancel()
	h, err := c.History(ctx, client.HistoryRequest{Path: doc})
	if err != nil {
		r.Fatalf("GET /history: %v", err)
	}
	if len(h.Entries) != 2 || h.Entries[0].Seq != seq2 || h.Entries[1].Seq != seq1 || h.Entries[1].Op != "add" {
		r.Fatalf("GET /history %s: %s, want seq %d then %d (add)", doc, h.Raw, seq2, seq1)
	}
	r.ok("GET /history lists both versions newest first")
	if res := E.hum(r, key, nil, "log", doc); commandMissing(res) {
		r.gap("`hum log` (CLI, PR #5; the MCP tool hum_log exists)")
	} else if res.exit != 0 {
		r.Fatalf("hum log: %s", res)
	}

	if _, err := c.Changeset(ctx, seq2, ""); err != nil {
		if ce, ok := client.AsError(err); ok && ce.Code == apierr.NotFound && strings.Contains(ce.Message, "no such endpoint") {
			r.note("GET /changesets/{seq} (docs/acceptance.md row 4) is not served by internal/api (PR #7)")
		} else {
			r.Fatalf("GET /changesets/%d: %v", seq2, err)
		}
	}
	r.finish()
}

// Row 5: write and merge. 19.7: open a draft, write, submit; main's version
// goes up by one.
func TestRow05WriteAndMerge(t *testing.T) {
	r := row(t, 5, "write and merge: draft, write, submit, main +1")
	repo := repoName(5)
	E.createRepo(r, repo)
	key := E.writerKey(r, repo)
	before := E.mainSeq(r)

	d := E.humOK(r, key, nil, "draft", "new", "first file", "--paths", "/"+repo+"/")
	id := str(d.obj, "draft_id")
	if !strings.HasPrefix(id, "d_") {
		r.Fatalf("hum draft new: no draft_id: %s", d)
	}
	w := E.humOK(r, key, []byte("hello hum\n"), "write", "/"+repo+"/hello.txt", "--draft", id, "-m", "say hello")
	if str(w.obj, "rev") != "1" {
		r.Fatalf("hum write: rev %s, want 1", str(w.obj, "rev"))
	}
	patch := "--- /dev/null\n+++ b/" + repo + "/hello.txt\n"
	if p := E.humOK(r, key, nil, "diff", id, "--patch"); !strings.HasPrefix(unifiedOf(p.obj), patch) ||
		!strings.Contains(unifiedOf(p.obj), "+hello hum\n") {
		r.Fatalf("hum diff %s --patch: %s, want a unified diff adding hello.txt", id, p)
	} else {
		patch = unifiedOf(p.obj)
	}
	s := E.humOK(r, key, nil, "submit", id)
	if str(s.obj, "merged") != "true" || str(s.obj, "seq") != fmt.Sprint(before+1) {
		r.Fatalf("hum submit: %s, want merged at main@%d", s, before+1)
	}
	if sh := E.humOK(r, key, nil, "show", fmt.Sprintf("main@%d", before+1), "--patch"); unifiedOf(asMap(sh.obj["diff"])) != patch {
		r.Fatalf("hum show main@%d --patch: %s, want the draft's patch %q", before+1, sh, patch)
	}
	if after := E.mainSeq(r); after != before+1 {
		r.Fatalf("main went from %d to %d, want +1", before, after)
	}
	cat := E.humOK(r, key, nil, "cat", "/"+repo+"/hello.txt")
	if str(cat.obj, "content") != "hello hum\n" {
		r.Fatalf("hum cat after merge: %s", cat)
	}
	show := E.humOK(r, key, nil, "draft", "show", id)
	if str(show.obj, "state") != "merged" {
		r.Fatalf("hum draft show after merge: state %s", str(show.obj, "state"))
	}
	r.ok("hum draft new, write, submit: main %d -> %d, file readable, draft merged", before, before+1)
	r.ok("hum diff <draft> --patch and hum show main@%d --patch print the same unified diff", before+1)
	r.finish()
}

// unifiedOf is the "unified" text of a diff body's only entry, "" when the
// body has not exactly one entry.
func unifiedOf(body map[string]any) string {
	es, _ := body["entries"].([]any)
	if len(es) != 1 {
		return ""
	}
	u, _ := asMap(es[0])["unified"].(string)
	return u
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// Row 6: non-conflicting edits auto-merge. 19.7: two drafts change
// different places of one file; both submits succeed and the result has
// both changes.
func TestRow06AutoMerge(t *testing.T) {
	r := row(t, 6, "non-conflicting edits to one file both merge")
	repo := repoName(6)
	E.createRepo(r, repo)
	key := E.writerKey(r, repo)
	path := "/" + repo + "/notes.md"
	base := lines(30, "base")
	commit(r, E.client(key), repo, "seed", map[string]string{path: base})

	a := str(E.humOK(r, key, nil, "draft", "new", "edit top", "--paths", path).obj, "draft_id")
	b := str(E.humOK(r, key, nil, "draft", "new", "edit bottom", "--paths", path).obj, "draft_id")
	va := strings.Replace(base, "base line 3\n", "A changed line 3\n", 1)
	vb := strings.Replace(base, "base line 27\n", "B changed line 27\n", 1)
	E.humOK(r, key, []byte(va), "write", path, "--draft", a)
	E.humOK(r, key, []byte(vb), "write", path, "--draft", b)
	E.humOK(r, key, nil, "submit", a)
	sb := E.humOK(r, key, nil, "submit", b)
	am, _ := sb.obj["auto_merged"].([]any)
	if len(am) != 1 || str(am[0].(map[string]any), "path") != path {
		r.Fatalf("second submit: auto_merged %v, want %s", sb.obj["auto_merged"], path)
	}
	got := str(E.humOK(r, key, nil, "cat", path).obj, "content")
	want := strings.Replace(va, "base line 27\n", "B changed line 27\n", 1)
	if got != want {
		r.Fatalf("merged file has not both edits:\n%s", got)
	}
	r.ok("both drafts merged; the second reports auto_merged; the file has both edits")
	r.finish()
}

// Row 7: conflicts come back structured. 19.7: two drafts change the same
// line; the later submit is refused with the error code, file, line
// numbers, both sides' content and next commands.
func TestRow07Conflict(t *testing.T) {
	r := row(t, 7, "same-line edits: later submit gets a structured conflict")
	repo := repoName(7)
	E.createRepo(r, repo)
	key := E.writerKey(r, repo)
	path := "/" + repo + "/config.txt"
	base := lines(10, "base")
	commit(r, E.client(key), repo, "seed", map[string]string{path: base})

	a := str(E.humOK(r, key, nil, "draft", "new", "a", "--paths", path).obj, "draft_id")
	b := str(E.humOK(r, key, nil, "draft", "new", "b", "--paths", path).obj, "draft_id")
	E.humOK(r, key, []byte(strings.Replace(base, "base line 5\n", "from A\n", 1)), "write", path, "--draft", a)
	E.humOK(r, key, []byte(strings.Replace(base, "base line 5\n", "from B\n", 1)), "write", path, "--draft", b)
	E.humOK(r, key, nil, "submit", a)
	res := E.hum(r, key, nil, "submit", b)
	if res.exit != apierr.ExitReread || res.errCode() != string(apierr.MergeConflict) {
		r.Fatalf("second submit: %s, want exit %d MERGE_CONFLICT", res, apierr.ExitReread)
	}
	errObj, _ := res.obj["error"].(map[string]any)
	next, _ := errObj["next"].([]any)
	if len(next) == 0 || !strings.Contains(fmt.Sprint(next), b) {
		r.Fatalf("MERGE_CONFLICT next commands %v do not name the draft %s", next, b)
	}
	var det client.ConflictDetails
	raw, _ := json.Marshal(errObj["details"])
	decode(r, raw, &det)
	if det.DraftID != b || len(det.Conflicts) != 1 {
		r.Fatalf("conflict details: %s", raw)
	}
	cf := det.Conflicts[0]
	if cf.Path != path || len(cf.Hunks) != 1 {
		r.Fatalf("conflict: path %s hunks %d, want %s with one hunk: %s", cf.Path, len(cf.Hunks), path, raw)
	}
	h := cf.Hunks[0]
	if h.BaseLines.From != 5 || h.BaseLines.To != 5 || h.TargetLines.From != 5 || h.DraftLines.From != 5 ||
		!strings.Contains(h.Target, "from A") || !strings.Contains(h.Draft, "from B") || !strings.Contains(h.Base, "base line 5") {
		r.Fatalf("conflict hunk: %+v, want line 5 with base, A (target) and B (draft)", h)
	}
	if len(cf.Resolve) == 0 {
		r.Fatalf("conflict has no resolve options: %s", raw)
	}
	r.ok("MERGE_CONFLICT (exit %d) with the file, line 5 on all three sides, base/target/draft text and next commands", res.exit)
	if d := E.humOK(r, key, nil, "draft", "show", b); str(d.obj, "state") != "conflicted" {
		r.note("draft %s is %q after the refused merge, not conflicted", b, str(d.obj, "state"))
	}
	ctx, cancel := ctxT()
	defer cancel()
	if _, err := E.client(key).DraftConflicts(ctx, b); err != nil {
		if ce, ok := client.AsError(err); ok && strings.Contains(ce.Message, "no such endpoint") {
			r.note("GET /drafts/{id}/conflicts (docs/acceptance.md row 7) is not served by internal/api (PR #7); hum_draft_status over MCP calls it")
		} else {
			r.Fatalf("GET /drafts/%s/conflicts: %v", b, err)
		}
	}
	r.finish()
}

// Row 9: a replayed request takes effect once. 19.7: the same submit sent
// twice adds one version.
func TestRow09Idempotency(t *testing.T) {
	r := row(t, 9, "same submit sent twice adds one version")
	repo := repoName(9)
	E.createRepo(r, repo)
	key := E.writerKey(r, repo)
	id := str(E.humOK(r, key, nil, "draft", "new", "once", "--paths", "/"+repo+"/").obj, "draft_id")
	E.humOK(r, key, []byte("x\n"), "write", "/"+repo+"/x.txt", "--draft", id)
	before := E.mainSeq(r)
	idem := "e2e-row9-" + runID
	first := E.humOK(r, key, nil, "submit", id, "--rev", "1", "--idempotency-key", idem)
	second := E.humOK(r, key, nil, "submit", id, "--rev", "1", "--idempotency-key", idem)
	if string(first.stdout) != string(second.stdout) {
		r.Fatalf("replayed submit differs:\n%s\n%s", first.stdout, second.stdout)
	}
	if after := E.mainSeq(r); after != before+1 {
		r.Fatalf("main went from %d to %d after two identical submits, want +1", before, after)
	}
	r.ok("two `hum submit --idempotency-key` runs: one version, identical output")
	x := E.do(r, http.MethodPost, "/api/v1/drafts/"+id+"/merge", key, map[string]any{"rev": 1}, idem)
	if x.status != http.StatusOK || x.hdr.Get("Idempotent-Replayed") != "true" {
		r.Fatalf("raw replay: HTTP %d, Idempotent-Replayed %q", x.status, x.hdr.Get("Idempotent-Replayed"))
	}
	if after := E.mainSeq(r); after != before+1 {
		r.Fatalf("main moved on the third replay: %d", after)
	}
	r.ok("a third send answers with Idempotent-Replayed: true")
	y := E.do(r, http.MethodPost, "/api/v1/drafts/"+id+"/merge", key, map[string]any{"rev": 2}, idem)
	if y.errCode() != string(apierr.IdemKeyReused) {
		r.Fatalf("same key, different body: HTTP %d %s, want IDEM_KEY_REUSED", y.status, y.body)
	}
	r.ok("same key with another body is IDEM_KEY_REUSED")
	r.finish()
}

// Row 10: path scopes hold. 19.7: a docs/-only key writing src/ is refused
// with PATH_FORBIDDEN.
func TestRow10PathScope(t *testing.T) {
	r := row(t, 10, "docs/-only key cannot write src/: PATH_FORBIDDEN")
	repo := repoName(10)
	E.createRepo(r, repo)
	docs, src := "/"+repo+"/docs/", "/"+repo+"/src/"
	k := E.issueKey(r, "docs-"+repo, []string{docs}, []string{"read", "write", "merge"}).Secret

	res := E.hum(r, k, nil, "draft", "new", "sneak", "--paths", src)
	if res.exit == 0 || res.errCode() != string(apierr.PathForbidden) {
		r.Fatalf("draft on src/ with a docs/ key: %s, want PATH_FORBIDDEN", res)
	}
	r.ok("opening a draft on src/ is PATH_FORBIDDEN")

	id := str(E.humOK(r, k, nil, "draft", "new", "docs", "--paths", docs).obj, "draft_id")
	w := E.hum(r, k, []byte("x\n"), "write", src+"main.go", "--draft", id)
	if w.exit == 0 || w.errCode() != string(apierr.PathForbidden) {
		r.Fatalf("writing src/ into a docs/ draft: %s, want PATH_FORBIDDEN", w)
	}
	r.ok("writing src/main.go is PATH_FORBIDDEN")
	E.humOK(r, k, []byte("ok\n"), "write", docs+"a.md", "--draft", id)
	E.humOK(r, k, nil, "submit", id)
	r.ok("the same key still writes and merges docs/")
	r.finish()
}

// Row 11: append-only files. 19.7: two drafts each add a line to the end of
// CHANGELOG.md; both merge and both lines are there.
func TestRow11Append(t *testing.T) {
	r := row(t, 11, "append strategy: two CHANGELOG lines both merge")
	repo := repoName(11)
	E.createRepo(r, repo)
	admin := E.client(E.adminKey)
	path := "/" + repo + "/CHANGELOG.md"
	commit(r, admin, repo, "merge rules", map[string]string{
		"/" + repo + "/.hum/merge.yaml": "rules:\n  - paths: [\"CHANGELOG.md\"]\n    strategy: append\n",
		path:                            "# changelog\n- v0.0.1\n",
	})
	key := E.writerKey(r, repo)
	a := str(E.humOK(r, key, nil, "draft", "new", "a", "--paths", path).obj, "draft_id")
	b := str(E.humOK(r, key, nil, "draft", "new", "b", "--paths", path).obj, "draft_id")
	E.humOK(r, key, []byte("# changelog\n- v0.0.1\n- from A\n"), "write", path, "--draft", a)
	E.humOK(r, key, []byte("# changelog\n- v0.0.1\n- from B\n"), "write", path, "--draft", b)
	E.humOK(r, key, nil, "submit", a)
	sb := E.humOK(r, key, nil, "submit", b)
	got := str(E.humOK(r, key, nil, "cat", path).obj, "content")
	if got != "# changelog\n- v0.0.1\n- from A\n- from B\n" {
		r.Fatalf("CHANGELOG.md after both merges:\n%s", got)
	}
	if am, _ := sb.obj["auto_merged"].([]any); len(am) != 1 || str(am[0].(map[string]any), "strategy") != "append" {
		r.note("second merge auto_merged = %v, expected one entry with strategy append", sb.obj["auto_merged"])
	}
	r.ok("both appended lines are in CHANGELOG.md, in merge order")
	r.finish()
}

// Row 12: active-change hints. 19.7: while draft A changes a file, B opening
// a draft on the same path gets A's draft back.
func TestRow12ActiveChanges(t *testing.T) {
	r := row(t, 12, "active-change hint: B's draft open returns A's draft")
	repo := repoName(12)
	E.createRepo(r, repo)
	keyA := E.writerKey(r, repo)
	keyB := E.issueKey(r, "b-"+repo, []string{"/" + repo + "/"}, []string{"read", "write", "merge"}).Secret
	path := "/" + repo + "/plan.md"
	commit(r, E.client(keyA), repo, "seed", map[string]string{path: "plan\n"})

	a := str(E.humOK(r, keyA, nil, "draft", "new", "A's edit", "--paths", path).obj, "draft_id")
	E.humOK(r, keyA, []byte("plan v2\n"), "write", path, "--draft", a)
	ob := E.humOK(r, keyB, nil, "draft", "new", "B's edit", "--paths", path)
	acs, _ := ob.obj["active_changes"].([]any)
	found := false
	for _, x := range acs {
		m, _ := x.(map[string]any)
		if str(m, "draft_id") == a && str(m, "path") == path {
			found = true
		}
	}
	if !found {
		r.Fatalf("B's hum draft new: active_changes %v, want A's draft %s on %s", ob.obj["active_changes"], a, path)
	}
	r.ok("B's hum draft new lists A's draft %s on %s", a, path)

	ctx, cancel := ctxT()
	defer cancel()
	ac, err := E.client(keyB).ActiveChanges(ctx, []string{path}, str(ob.obj, "draft_id"))
	if err != nil || len(ac.Items) == 0 || ac.Items[0].DraftID != a {
		r.Fatalf("GET /active-changes: %v %v", ac, err)
	}
	r.ok("GET /active-changes lists it too")
	cat := E.humOK(r, keyB, nil, "cat", path)
	if !strings.Contains(string(cat.stdout), a) {
		r.note("reading %s does not carry A's draft in active_changes", path)
	} else {
		r.ok("reading the file carries the hint")
	}
	r.finish()
}
