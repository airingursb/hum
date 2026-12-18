package pgcore

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func (e *env) repo(name string) {
	e.t.Helper()
	if _, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: name}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) agent(paths ...string) core.Caller {
	e.t.Helper()
	c, _ := e.key(core.IssueKeyRequest{Paths: paths, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	return c
}

func (e *env) open(c core.Caller, title string, paths ...string) core.OpenDraftResult {
	e.t.Helper()
	r, err := e.svc.OpenDraft(e.ctx, c, core.OpenDraftRequest{Title: title, Paths: paths})
	if err != nil {
		e.t.Fatalf("open draft: %v", err)
	}
	return r
}

func put(path, content string) core.Change {
	return core.Change{Path: path, Op: core.OpAdd, Content: []byte(content)}
}

func modify(path string, base core.Hash, content string) core.Change {
	return core.Change{Path: path, Op: core.OpModify, BaseBlob: &base, Content: []byte(content)}
}

func (e *env) write(c core.Caller, id string, rev int, ch ...core.Change) core.WriteChangesResult {
	e.t.Helper()
	r, err := e.svc.WriteChanges(e.ctx, c, core.WriteChangesRequest{DraftID: id, ExpectedRev: rev, Changes: ch})
	if err != nil {
		e.t.Fatalf("write: %v", err)
	}
	return r
}

func (e *env) read(c core.Caller, version, path string) core.FileResult {
	e.t.Helper()
	r, err := e.svc.ReadFiles(e.ctx, c, core.ReadFilesRequest{Version: version, Files: []core.FileReadSpec{{Path: path}}})
	if err != nil {
		e.t.Fatalf("read %s: %v", path, err)
	}
	return r.Files[0]
}

// commit opens a draft, writes the changes and merges it.
func (e *env) commit(c core.Caller, ch ...core.Change) core.MergeResult {
	e.t.Helper()
	d := e.open(c, "commit")
	w := e.write(c, d.Draft.ID, 0, ch...)
	m, err := e.svc.Merge(e.ctx, c, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	if err != nil {
		e.t.Fatalf("merge: %v", err)
	}
	return m
}

func h(s string) core.Hash { return sha256.Sum256([]byte(s)) }

// Acceptance 5: open, write, merge; the version goes up by one.
func TestOpenWriteMerge(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	d := e.open(a, "first", "/kb/docs/")
	if d.Draft.BaseSeq != 0 || d.Draft.State != core.DraftOpen || d.Draft.Paths[0] != "/kb/docs/" {
		t.Fatalf("draft %+v", d.Draft)
	}
	// upload path for one file, inline content for the other
	big := strings.Repeat("line\n", 10)
	probe, err := e.svc.CheckUploads(e.ctx, a, d.Draft.ID, []core.UploadProbe{{Path: "/kb/docs/b.md", SHA256: h(big), Size: int64(len(big))}})
	must(t, err)
	if !probe[0].Need {
		t.Fatal("upload should be needed")
	}
	_, err = e.svc.Upload(e.ctx, a, d.Draft.ID, h("x"), int64(len(big)), strings.NewReader(big))
	wantCode(t, err, apierr.HashMismatch)
	up, err := e.svc.Upload(e.ctx, a, d.Draft.ID, h(big), int64(len(big)), strings.NewReader(big))
	must(t, err)
	if up.State != 3 {
		t.Fatalf("upload %+v", up)
	}
	bh := h(big)
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 0, Changes: []core.Change{put("/kb/src/x.go", "x")}})
	wantCode(t, err, apierr.OutOfDraftScope)
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 3, Changes: []core.Change{put("/kb/docs/a.md", "x")}})
	wantCode(t, err, apierr.RevMismatch)
	w := e.write(a, d.Draft.ID, 0, put("/kb/docs/a.md", "hello\n"), core.Change{Path: "/kb/docs/b.md", Op: core.OpAdd, NewBlob: &bh})
	if w.Rev != 1 || len(w.Changed) != 2 {
		t.Fatalf("write %+v", w)
	}
	// draft view reads the draft content; main does not have it yet
	if f := e.read(a, "draft/"+d.Draft.ID, "/kb/docs/a.md"); !f.Exists || string(f.Content) != "hello\n" {
		t.Fatalf("draft read %+v", f)
	}
	if f := e.read(a, "main", "/kb/docs/a.md"); f.Exists {
		t.Fatal("main should not have the file yet")
	}
	m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: 1})
	must(t, err)
	if m.Seq != 1 || m.Unchanged || m.Attempts != 1 {
		t.Fatalf("merge %+v", m)
	}
	f := e.read(a, "main", "/kb/docs/a.md")
	if !f.Exists || string(f.Content) != "hello\n" || f.Blob != h("hello\n") {
		t.Fatalf("main read %+v", f)
	}
	got, err := e.svc.GetDraft(e.ctx, a, d.Draft.ID)
	must(t, err)
	if got.State != core.DraftMerged || got.MergedSeq != 1 {
		t.Fatalf("draft after merge %+v", got)
	}
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: 1})
	wantCode(t, err, apierr.DraftClosed)

	// events and audit were written in the same transactions
	var types []string
	rows, err := e.pool.Query(e.ctx, `SELECT type FROM outbox ORDER BY event_id`)
	must(t, err)
	for rows.Next() {
		var s string
		must(t, rows.Scan(&s))
		types = append(types, s)
	}
	rows.Close()
	want := "draft.created,draft.revised,changeset.merged,draft.state_changed"
	if strings.Join(types, ",") != want {
		t.Fatalf("events %v", types)
	}
	var payload string
	must(t, e.pool.QueryRow(e.ctx, `SELECT payload::text FROM outbox WHERE type = 'changeset.merged'`).Scan(&payload))
	var pm map[string]any
	must(t, json.Unmarshal([]byte(payload), &pm))
	if pm["seq"].(float64) != 1 || len(pm["files"].([]any)) != 2 || !strings.HasPrefix(pm["hash"].(string), "sha256:") {
		t.Fatalf("payload %s", payload)
	}
	if len(e.note.ids) != 4 {
		t.Fatalf("notified %v", e.note.ids)
	}
	rep, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
	must(t, err)
	if !rep.OK || len(rep.Lines) == 0 || !rep.Lines[0].OK || rep.Lines[0].Checked != 1 {
		t.Fatalf("verify %+v %+v", rep, rep.FirstFailure)
	}
}

// Acceptance 4: tree, line ranges, batch get, history, main@N, changesets, refs.
func TestReads(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/docs/a.md", "one\ntwo\nthree\n"), put("/kb/docs/sub/c.md", "c\n"), put("/kb/README.md", "r\n"))
	e.commit(a, modify("/kb/docs/a.md", h("one\ntwo\nthree\n"), "one\nTWO\nthree\nfour\n"))

	tree, err := e.svc.ListTree(e.ctx, a, core.ListTreeRequest{Path: "/kb/", Depth: 2})
	must(t, err)
	if len(tree.Entries) != 2 || tree.Entries[0].Name != "README.md" || tree.Entries[1].Name != "docs" || len(tree.Entries[1].Children) != 2 {
		t.Fatalf("tree %+v", tree.Entries)
	}
	r, err := e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Version: "main@1", Files: []core.FileReadSpec{
		{Path: "/kb/docs/a.md", Lines: []core.LineRange{{From: 2, To: 2}}},
		{Path: "/kb/docs/missing.md"},
		{Path: "/kb/README.md"},
	}})
	must(t, err)
	if r.Version.Seq != 1 || r.Files[0].Ranges[0].Text != "two\n" || r.Files[0].TotalLines != 3 || r.Files[1].Exists || string(r.Files[2].Content) != "r\n" {
		t.Fatalf("batch %+v", r.Files)
	}
	f := e.read(a, "main", "/kb/docs/a.md")
	if string(f.Content) != "one\nTWO\nthree\nfour\n" {
		t.Fatalf("head %q", f.Content)
	}
	hist, err := e.svc.History(e.ctx, a, core.HistoryRequest{Path: "/kb/docs/a.md"})
	must(t, err)
	if len(hist.Entries) != 2 || hist.Entries[0].Seq != 2 || hist.Entries[1].Op != core.OpAdd {
		t.Fatalf("history %+v", hist.Entries)
	}
	cs, err := e.svc.Changeset(e.ctx, a, "main", 1)
	must(t, err)
	if cs.FileCount != 3 || len(cs.Files) != 3 || cs.Hash == (core.Hash{}) {
		t.Fatalf("changeset %+v", cs)
	}
	refs, err := e.svc.Refs(e.ctx, a)
	must(t, err)
	if refs[0].Name != "main" || refs[0].HeadSeq != 2 || refs[0].HeadHash == (core.Hash{}) {
		t.Fatalf("refs %+v", refs)
	}
	diff, err := e.svc.Diff(e.ctx, a, core.DiffRequest{From: "main@0", To: "main@2", Prefix: "/kb/docs/"})
	must(t, err)
	if len(diff.Entries) != 2 || diff.Entries[0].Op != core.OpAdd {
		t.Fatalf("diff %+v", diff.Entries)
	}
	_, err = e.svc.ResolveVersion(e.ctx, a, "main-green")
	wantCode(t, err, apierr.InvalidArgument)
	_, err = e.svc.ResolveVersion(e.ctx, a, "main@99")
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Files: []core.FileReadSpec{{Path: "/other/x"}}})
	wantCode(t, err, apierr.PathForbidden)

	// a docs-only key sees only docs in the tree
	docs, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/docs/"}, Ops: []core.Op{core.OpRead}})
	tree, err = e.svc.ListTree(e.ctx, docs, core.ListTreeRequest{Path: "/kb/"})
	must(t, err)
	if len(tree.Entries) != 1 || tree.Entries[0].Name != "docs" {
		t.Fatalf("docs tree %+v", tree.Entries)
	}

	// deleting the only file of a directory removes the directory
	e.commit(a, core.Change{Path: "/kb/docs/sub/c.md", Op: core.OpDelete, BaseBlob: ptr(h("c\n"))})
	tree, err = e.svc.ListTree(e.ctx, a, core.ListTreeRequest{Path: "/kb/docs/"})
	must(t, err)
	if len(tree.Entries) != 1 || tree.Entries[0].Name != "a.md" {
		t.Fatalf("after delete %+v", tree.Entries)
	}
	old, err := e.svc.ListTree(e.ctx, a, core.ListTreeRequest{Path: "/kb/docs/", Version: "main@2"})
	must(t, err)
	if len(old.Entries) != 2 {
		t.Fatalf("old tree %+v", old.Entries)
	}
}

func ptr(x core.Hash) *core.Hash { return &x }

// Acceptance 10: a docs-only key cannot write src.
func TestPathForbidden(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	docs := e.agent("/kb/docs/")
	_, err := e.svc.OpenDraft(e.ctx, docs, core.OpenDraftRequest{Paths: []string{"/kb/src/"}})
	ce := wantCode(t, err, apierr.PathForbidden)
	if det := ce.Details.(*core.PathForbiddenDetails); det.Path != "/kb/src/" || det.Need != core.OpWrite {
		t.Fatalf("details %+v", det)
	}
	d := e.open(docs, "x")
	_, err = e.svc.WriteChanges(e.ctx, docs, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put("/kb/src/main.go", "x")}})
	wantCode(t, err, apierr.PathForbidden)
	_, err = e.svc.OpenDraft(e.ctx, e.agent("/"), core.OpenDraftRequest{Paths: []string{"/norepo/"}})
	wantCode(t, err, apierr.InvalidPath)
}

// Acceptance 6: two drafts change different parts of one file; both merge.
func TestAutoMerge(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a, b := e.agent("/kb/"), e.agent("/kb/")
	base := "a\nb\nc\n"
	e.commit(a, put("/kb/log.md", base))
	da := e.open(a, "A")
	db := e.open(b, "B")
	wa := e.write(a, da.Draft.ID, 0, modify("/kb/log.md", h(base), base+"from a\n"))
	wb := e.write(b, db.Draft.ID, 0, modify("/kb/log.md", h(base), base+"from b\n"))
	if _, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: da.Draft.ID, Rev: wa.Rev}); err != nil {
		t.Fatal(err)
	}
	m, err := e.svc.Merge(e.ctx, b, core.MergeRequest{DraftID: db.Draft.ID, Rev: wb.Rev})
	must(t, err)
	if m.Seq != 3 || len(m.AutoMerged) != 1 || m.AutoMerged[0].Path != "/kb/log.md" || m.AutoMerged[0].WithRef != "main@2" {
		t.Fatalf("merge %+v", m)
	}
	if f := e.read(a, "main", "/kb/log.md"); string(f.Content) != base+"from a\nfrom b\n" {
		t.Fatalf("merged %q", f.Content)
	}
	cs, err := e.svc.Changeset(e.ctx, a, "main", 3)
	must(t, err)
	if cs.AutoMergedFiles != 1 || cs.Files[0].MergeKind == core.MergeAsIs {
		t.Fatalf("changeset %+v", cs)
	}
}

// Acceptance 7: a conflict comes back structured; resolve and merge.
func TestConflictAndResolve(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a, b := e.agent("/kb/"), e.agent("/kb/")
	e.commit(a, put("/kb/x.md", "base\n"))
	da, db := e.open(a, "A"), e.open(b, "B")
	wa := e.write(a, da.Draft.ID, 0, modify("/kb/x.md", h("base\n"), "mine a\n"))
	wb := e.write(b, db.Draft.ID, 0, modify("/kb/x.md", h("base\n"), "mine b\n"))
	if _, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: da.Draft.ID, Rev: wa.Rev}); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Merge(e.ctx, b, core.MergeRequest{DraftID: db.Draft.ID, Rev: wb.Rev})
	ce := wantCode(t, err, apierr.MergeConflict)
	det := ce.Details.(*core.ConflictDetails)
	c := det.Conflicts[0]
	if det.Against != "main@2" || c.Path != "/kb/x.md" || c.Kind != core.ConflictBothModified || *c.Base != h("base\n") ||
		*c.Target != h("mine a\n") || *c.Draft != h("mine b\n") || len(c.Hunks) != 1 || len(c.TargetChanges) != 1 || c.TargetChanges[0].Seq != 2 {
		t.Fatalf("conflict %+v", c)
	}
	got, err := e.svc.Conflicts(e.ctx, b, db.Draft.ID)
	must(t, err)
	if len(got.Conflicts) != 1 || got.Conflicts[0].Kind != core.ConflictBothModified || len(got.Conflicts[0].Hunks) != 1 {
		t.Fatalf("stored conflicts %+v", got)
	}
	dr, _ := e.svc.GetDraft(e.ctx, b, db.Draft.ID)
	if dr.State != core.DraftConflicted || dr.Conflicts != 1 {
		t.Fatalf("draft %+v", dr)
	}
	_, err = e.svc.Merge(e.ctx, b, core.MergeRequest{DraftID: db.Draft.ID, Rev: wb.Rev})
	wantCode(t, err, apierr.ConflictUnresolved)
	r, err := e.svc.Resolve(e.ctx, b, core.ResolveRequest{DraftID: db.Draft.ID, ExpectedRev: wb.Rev,
		Resolutions: []core.Resolution{{Path: "/kb/x.md", Take: core.TakeContent, Content: []byte("mine a\nmine b\n")}}})
	must(t, err)
	if r.State != core.DraftOpen || r.Rev != 2 {
		t.Fatalf("resolve %+v", r)
	}
	m, err := e.svc.Merge(e.ctx, b, core.MergeRequest{DraftID: db.Draft.ID, Rev: 2})
	must(t, err)
	if m.Seq != 3 || len(m.AutoMerged) != 0 {
		t.Fatalf("merge after resolve %+v", m)
	}
	if f := e.read(a, "main", "/kb/x.md"); string(f.Content) != "mine a\nmine b\n" {
		t.Fatalf("content %q", f.Content)
	}
}

func TestRebase(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a, b := e.agent("/kb/"), e.agent("/kb/")
	e.commit(a, put("/kb/x.md", "1\n"), put("/kb/y.md", "y\n"))
	db := e.open(b, "B")
	wb := e.write(b, db.Draft.ID, 0, modify("/kb/x.md", h("1\n"), "1\nb\n"), modify("/kb/y.md", h("y\n"), "y2\n"))
	e.commit(a, modify("/kb/x.md", h("1\n"), "1\na\n"), modify("/kb/y.md", h("y\n"), "y2\n"))
	r, err := e.svc.Rebase(e.ctx, b, core.RebaseRequest{DraftID: db.Draft.ID, ExpectedRev: wb.Rev})
	must(t, err)
	if r.Rev != 2 || r.State != core.DraftOpen || len(r.AutoMerged) != 1 || len(r.Changed) != 1 {
		t.Fatalf("rebase %+v", r)
	}
	dr, _ := e.svc.GetDraft(e.ctx, b, db.Draft.ID)
	if dr.BaseSeq != 2 || len(dr.Files) != 1 || dr.Files[0].Path != "/kb/x.md" {
		t.Fatalf("draft %+v", dr)
	}
	if f := e.read(b, "draft/"+db.Draft.ID, "/kb/x.md"); string(f.Content) != "1\na\nb\n" {
		t.Fatalf("rebased content %q", f.Content)
	}
	if f := e.read(b, "draft/"+db.Draft.ID+"@r1", "/kb/x.md"); string(f.Content) != "1\nb\n" {
		t.Fatalf("rev 1 content %q", f.Content)
	}
}

// 7.14 / D29: every file already equals main.
func TestMergeUnchanged(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/state.json", "{}\n"))
	d := e.open(a, "same")
	w := e.write(a, d.Draft.ID, 0, modify("/kb/state.json", h("{}\n"), "{}\n"))
	m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	if !m.Unchanged || m.Seq != 1 || len(m.Dropped) != 1 || m.ChangesetHash != (core.Hash{}) {
		t.Fatalf("merge %+v", m)
	}
	dr, _ := e.svc.GetDraft(e.ctx, a, d.Draft.ID)
	if dr.State != core.DraftMerged || !dr.MergedUnchanged || dr.MergedSeq != 1 {
		t.Fatalf("draft %+v", dr)
	}
	var res int
	must(t, e.pool.QueryRow(e.ctx, `SELECT result FROM audit_log WHERE action = 'draft.merge' ORDER BY id DESC LIMIT 1`).Scan(&res))
	if res != int(core.AuditUnchanged) {
		t.Fatalf("audit result %d", res)
	}
}

// Acceptance 9: the final result is stored with the merge; a retry with the
// same key adds no version.
func TestMergeIdempotency(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	d := e.open(a, "idem")
	w := e.write(a, d.Draft.ID, 0, put("/kb/a.md", "a\n"))
	scope := sha256.Sum256([]byte("user:x\nPOST\n/drafts/{id}/merge\nkey-1"))
	_, err := e.pool.Exec(e.ctx, `INSERT INTO idempotency_keys (scope_hash, principal, method, route, idem_key, request_sha256, state, locked_until, created_at)
	  VALUES ($1, 'user:x', 'POST', '/drafts/{id}/merge', 'key-1', $2, 1, now() + interval '1 minute', now())`, scope[:], scope[:])
	must(t, err)
	idem := &core.Idempotency{Key: "key-1", ScopeHash: scope[:], Encode: func(result any, err error) (int, []byte, error) {
		if err != nil {
			return 409, []byte(`{"error":{}}`), nil
		}
		m := result.(core.MergeResult)
		return 200, []byte(fmt.Sprintf(`{"seq":%d}`, m.Seq)), nil
	}}
	m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev, Idem: idem})
	must(t, err)
	var state, status int
	var body []byte
	must(t, e.pool.QueryRow(e.ctx, `SELECT state, status_code, response FROM idempotency_keys WHERE scope_hash = $1`, scope[:]).Scan(&state, &status, &body))
	// byte-exact: no jsonb re-serialisation (migration 0002)
	if state != 2 || status != 200 || string(body) != `{"seq":1}` {
		t.Fatalf("idem row %d %d %s", state, status, body)
	}
	var idemKey string
	must(t, e.pool.QueryRow(e.ctx, `SELECT idem_key FROM audit_log WHERE action = 'draft.merge'`).Scan(&idemKey))
	if idemKey != "key-1" {
		t.Fatalf("audit idem key %q", idemKey)
	}
	// a second call (what the API would do without the stored row) adds nothing
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev, Idem: idem})
	wantCode(t, err, apierr.DraftClosed)
	var head int64
	must(t, e.pool.QueryRow(e.ctx, `SELECT head_seq FROM refs WHERE ref_id = 1`).Scan(&head))
	if head != m.Seq {
		t.Fatalf("head %d", head)
	}
}

// freezeOnMerge freezes main the first time the merge asks it for a
// three-way merge, which is after the precheck and the attempt's head read
// and before the CAS on refs.
type freezeOnMerge struct {
	testMerger
	e    *env
	once sync.Once
}

func (m *freezeOnMerge) Merge3(st core.Strategy, base, target, draft []byte) ([]byte, bool, []core.Hunk, error) {
	m.once.Do(func() {
		_, err := m.e.pool.Exec(m.e.ctx, `UPDATE refs SET frozen = true, frozen_reason = 'maintenance', version = version + 1 WHERE ref_id = 1`)
		must(m.e.t, err)
	})
	return m.testMerger.Merge3(st, base, target, draft)
}

// 7.4: a freeze that lands between the precheck and the commit answers
// FROZEN, not REF_MOVED, and leaves the draft as it was.
func TestMergeFrozenMidway(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a, b := e.agent("/kb/"), e.agent("/kb/")
	base := "a\nb\nc\n"
	e.commit(a, put("/kb/log.md", base))
	db := e.open(b, "B")
	wb := e.write(b, db.Draft.ID, 0, modify("/kb/log.md", h(base), base+"from b\n"))
	moved := e.commit(a, modify("/kb/log.md", h(base), base+"from a\n"))

	e.svc.merger = &freezeOnMerge{e: e}
	_, err := e.svc.Merge(e.ctx, b, core.MergeRequest{DraftID: db.Draft.ID, Rev: wb.Rev})
	ce := wantCode(t, err, apierr.Frozen)
	if !strings.Contains(ce.Message, "maintenance") {
		t.Fatalf("message %q", ce.Message)
	}
	var head int64
	must(t, e.pool.QueryRow(e.ctx, `SELECT head_seq FROM refs WHERE ref_id = 1`).Scan(&head))
	if head != moved.Seq {
		t.Fatalf("head %d, want %d", head, moved.Seq)
	}
	got, err := e.svc.GetDraft(e.ctx, b, db.Draft.ID)
	must(t, err)
	if got.State != core.DraftOpen || got.Rev != wb.Rev {
		t.Fatalf("draft %+v", got)
	}

	// unfrozen, the same merge goes through
	_, err = e.pool.Exec(e.ctx, `UPDATE refs SET frozen = false, frozen_reason = NULL, version = version + 1 WHERE ref_id = 1`)
	must(t, err)
	e.svc.merger = &testMerger{}
	m, err := e.svc.Merge(e.ctx, b, core.MergeRequest{DraftID: db.Draft.ID, Rev: wb.Rev})
	must(t, err)
	if m.Seq != moved.Seq+1 || len(m.AutoMerged) != 1 {
		t.Fatalf("merge %+v", m)
	}
}

// Acceptance 8: 20 concurrent merges all land with contiguous versions.
func TestConcurrentMerges(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	const n = 20
	type job struct {
		c   core.Caller
		id  string
		rev int
	}
	jobs := make([]job, n)
	for i := range jobs {
		c := e.agent("/kb/")
		d := e.open(c, fmt.Sprintf("job %d", i))
		w := e.write(c, d.Draft.ID, 0, put(fmt.Sprintf("/kb/jobs/%02d.md", i), fmt.Sprintf("job %d\n", i)))
		jobs[i] = job{c, d.Draft.ID, w.Rev}
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	attempts := make([]int, n)
	for i := range jobs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// the CLI retries REF_MOVED with the same key up to 3 times (D24)
			for try := 0; try < 4; try++ {
				m, err := e.svc.Merge(e.ctx, jobs[i].c, core.MergeRequest{DraftID: jobs[i].id, Rev: jobs[i].rev})
				attempts[i] += m.Attempts
				errs[i] = err
				if coreCode(err) != apierr.RefMoved {
					return
				}
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("job %d: %v", i, err)
		}
	}
	var cnt, minSeq, maxSeq int64
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*), min(seq), max(seq) FROM changesets WHERE ref_id = 1`).Scan(&cnt, &minSeq, &maxSeq))
	if cnt != n || minSeq != 1 || maxSeq != n {
		t.Fatalf("changesets %d [%d,%d]", cnt, minSeq, maxSeq)
	}
	tree, err := e.svc.ListTree(e.ctx, e.admin, core.ListTreeRequest{Path: "/kb/jobs/"})
	must(t, err)
	if len(tree.Entries) != n {
		t.Fatalf("tree has %d", len(tree.Entries))
	}
	rep, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
	must(t, err)
	if !rep.OK {
		t.Fatalf("verify %+v", rep.FirstFailure)
	}
	t.Logf("CAS attempts per merge: %v", attempts)
}

// Acceptance 12: B opening a draft sees A's draft on the same paths.
func TestActiveChanges(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a, b := e.agent("/kb/"), e.agent("/kb/")
	da := e.open(a, "A work", "/kb/topics/x/")
	e.write(a, da.Draft.ID, 0, put("/kb/topics/x/notes.md", "n\n"))
	db := e.open(b, "B work", "/kb/topics/")
	var mod, decl bool
	for _, x := range db.Active {
		if x.DraftID != da.Draft.ID {
			t.Fatalf("unexpected hint %+v", x)
		}
		mod = mod || (x.How == "modified" && x.Path == "/kb/topics/x/notes.md")
		decl = decl || x.How == "declared"
	}
	if !mod || !decl {
		t.Fatalf("hints %+v", db.Active)
	}
	r, err := e.svc.ReadFiles(e.ctx, b, core.ReadFilesRequest{Files: []core.FileReadSpec{{Path: "/kb/topics/x/notes.md"}}, Hints: true})
	must(t, err)
	if len(r.Active) == 0 || r.Active[0].DraftID != da.Draft.ID {
		t.Fatalf("read hints %+v", r.Active)
	}
	act, err := e.svc.ActiveChanges(e.ctx, b, []string{"/kb/topics/x/notes.md"}, db.Draft.ID)
	must(t, err)
	if len(act) != 1 || act[0].How != "modified" {
		t.Fatalf("active %+v", act)
	}
}

func TestNameRules(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/Readme.md", "r\n"), put("/kb/dir/f.md", "f\n"))
	d := e.open(a, "names")
	_, err := e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put("/kb/README.md", "x")}})
	wantCode(t, err, apierr.CaseCollision)
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put("/kb/dir", "x")}})
	wantCode(t, err, apierr.FileDirConflict)
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put("/kb/Readme.md/x", "x")}})
	wantCode(t, err, apierr.FileDirConflict)
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{
		modify("/kb/Readme.md", h("wrong"), "x")}})
	ce := wantCode(t, err, apierr.BaseMismatch)
	if det := ce.Details.(*core.BaseMismatchDetails); *det.Paths[0].Actual != h("r\n") {
		t.Fatalf("details %+v", det)
	}
}

func TestMergeYAMLAndRetention(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	cfg := "rules:\n  - paths: [\"**/*.log\"]\n    strategy: append\nretention:\n  - paths: [\"state/**\"]\n    keep_versions: 3\n"
	d := e.open(a, "cfg")
	w := e.write(a, d.Draft.ID, 0, put("/kb/.hum/merge.yaml", cfg))
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	ce := wantCode(t, err, apierr.OpForbidden) // D30: retention change needs admin
	if ce.Details.(*core.PathForbiddenDetails).Need != core.OpAdmin {
		t.Fatalf("details %+v", ce.Details)
	}
	bad := e.open(a, "bad")
	wb := e.write(a, bad.Draft.ID, 0, put("/kb/.hum/merge.yaml", "retention:\n  - paths: [\"x/**\"]\n"))
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: bad.Draft.ID, Rev: wb.Rev})
	ce = wantCode(t, err, apierr.InvalidArgument)
	if det := ce.Details.(*core.ConfigInvalidDetails); det.Reason != "missing_keep" || det.Line != 2 {
		t.Fatalf("details %+v", det)
	}
	adm, _ := e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin}})
	da := e.open(adm, "cfg")
	wa := e.write(adm, da.Draft.ID, 0, put("/kb/.hum/merge.yaml", cfg))
	m, err := e.svc.Merge(e.ctx, adm, core.MergeRequest{DraftID: da.Draft.ID, Rev: wa.Rev})
	must(t, err)
	info, err := e.svc.Retention(e.ctx, a, "/kb/state/a.json", "")
	must(t, err)
	if info.Keep != "limited" || info.Rule.KeepVersions != 3 || info.RuleSetSeq != m.Seq {
		t.Fatalf("retention %+v", info)
	}
	info, err = e.svc.Retention(e.ctx, a, "/kb/other.md", "")
	must(t, err)
	if info.Keep != "all" {
		t.Fatalf("retention other %+v", info)
	}
	var n int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM merge_rules WHERE repo_id = 1 AND strategy = 2`).Scan(&n))
	if n != 1 {
		t.Fatalf("merge rules %d", n)
	}
}

func TestAbandonRestoreExpire(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	d := e.open(a, "x")
	ab, err := e.svc.Abandon(e.ctx, a, d.Draft.ID, nil)
	must(t, err)
	if ab.State != core.DraftAbandoned || ab.ClosedAt == nil {
		t.Fatalf("abandon %+v", ab)
	}
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put("/kb/a", "a")}})
	ce := wantCode(t, err, apierr.DraftClosed)
	if ce.Details.(*core.DraftClosedDetails).RestoreUntil == nil {
		t.Fatal("restore_until missing")
	}
	rs, err := e.svc.Restore(e.ctx, a, d.Draft.ID, nil)
	must(t, err)
	if rs.State != core.DraftOpen {
		t.Fatalf("restore %+v", rs)
	}
	n, err := e.svc.ExpireDrafts(e.ctx, rs.ExpiresAt.Add(time.Second))
	must(t, err)
	if n != 1 {
		t.Fatalf("expired %d", n)
	}
	got, _ := e.svc.GetDraft(e.ctx, a, d.Draft.ID)
	if got.State != core.DraftExpired {
		t.Fatalf("state %v", got.State)
	}
	list, err := e.svc.ListDrafts(e.ctx, a, core.ListDraftsRequest{States: []core.DraftState{core.DraftExpired}})
	must(t, err)
	if len(list.Drafts) != 1 {
		t.Fatalf("list %+v", list)
	}
}
