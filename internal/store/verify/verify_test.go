package verify_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
	"github.com/airingursb/hum/internal/store/verify"
)

type env struct {
	t     *testing.T
	ctx   context.Context
	pool  *pgxpool.Pool
	root  string
	objs  *store.FSStore
	svc   *pgcore.Service
	admin core.Caller
	head  int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db := pgtest.New(t)
	root := t.TempDir()
	objs, err := store.NewFSStore(root)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := pgcore.New(pgcore.Config{Pool: db.Pool, Objects: objs})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	issued, err := svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	admin, err := svc.Authenticate(ctx, issued.Secret)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	e := &env{t: t, ctx: ctx, pool: db.Pool, root: root, objs: objs, svc: svc, admin: admin}
	if _, err := svc.CreateRepo(ctx, admin, core.CreateRepoRequest{Name: "kb"}); err != nil {
		t.Fatalf("create repo: %v", err)
	}
	return e
}

func h(s string) core.Hash { return sha256.Sum256([]byte(s)) }

func add(p, content string) core.Change {
	return core.Change{Path: p, Op: core.OpAdd, Content: []byte(content)}
}

func modify(p, old, content string) core.Change {
	b := h(old)
	return core.Change{Path: p, Op: core.OpModify, BaseBlob: &b, Content: []byte(content)}
}

func del(p, old string) core.Change {
	b := h(old)
	return core.Change{Path: p, Op: core.OpDelete, BaseBlob: &b}
}

func chmod(p, old string, m core.Mode) core.Change {
	b := h(old)
	return core.Change{Path: p, Op: core.OpChmod, BaseBlob: &b, Mode: m}
}

// commit opens a draft on main, writes the changes and merges it.
func (e *env) commit(ch ...core.Change) int64 {
	e.t.Helper()
	d, err := e.svc.OpenDraft(e.ctx, e.admin, core.OpenDraftRequest{Title: "c"})
	if err != nil {
		e.t.Fatalf("open draft: %v", err)
	}
	w, err := e.svc.WriteChanges(e.ctx, e.admin, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: d.Draft.Rev, Changes: ch})
	if err != nil {
		e.t.Fatalf("write: %v", err)
	}
	m, err := e.svc.Merge(e.ctx, e.admin, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	if err != nil {
		e.t.Fatalf("merge: %v", err)
	}
	e.head = m.Seq
	return m.Seq
}

// history writes a small main line with adds, modifies, a delete that
// empties a directory, a mode change and a directory coming back.
func (e *env) history() (seqs map[string]int64) {
	seqs = map[string]int64{}
	seqs["add"] = e.commit(add("/kb/a.md", "a1\n"), add("/kb/docs/b.md", "b1\n"), add("/kb/docs/deep/c.md", "c1\n"))
	seqs["modify"] = e.commit(modify("/kb/a.md", "a1\n", "a2\n"))
	seqs["delete"] = e.commit(del("/kb/docs/deep/c.md", "c1\n"))
	seqs["chmod"] = e.commit(chmod("/kb/docs/b.md", "b1\n", core.ModeExec))
	seqs["readd"] = e.commit(add("/kb/docs/deep/d.md", "d1\n"), add("/kb/tools/run.sh", "echo\n"))
	seqs["modify2"] = e.commit(modify("/kb/docs/b.md", "b1\n", "b2\n"))
	return seqs
}

func (e *env) run(opts verify.Options) verify.Report {
	e.t.Helper()
	rep, err := verify.Run(e.ctx, e.pool, e.objs, opts)
	if err != nil {
		e.t.Fatalf("run: %v", err)
	}
	return rep
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	tag, err := e.pool.Exec(e.ctx, sql, args...)
	if err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	if tag.RowsAffected() == 0 {
		e.t.Fatalf("%s: no rows changed", sql)
	}
}

func (e *env) objectFile(content string) string {
	return filepath.Join(e.root, filepath.FromSlash(store.BlobKey(1, h(content), false)))
}

func dump(t *testing.T, rep verify.Report) string {
	t.Helper()
	b, _ := json.MarshalIndent(rep, "", "  ")
	return string(b)
}

func wantOK(t *testing.T, rep verify.Report) {
	t.Helper()
	if !rep.OK {
		t.Fatalf("report not OK:\n%s", dump(t, rep))
	}
	for _, c := range rep.Checks {
		if c.Status != verify.StatusOK {
			t.Fatalf("check %s is %s:\n%s", c.Name, c.Status, dump(t, rep))
		}
	}
}

// findProblem returns the problems of check name matching kind and pred.
func findProblem(rep verify.Report, name, kind string, pred func(verify.Problem) bool) []verify.Problem {
	c := rep.Check(name)
	if c == nil {
		return nil
	}
	var out []verify.Problem
	for _, p := range c.Problems {
		if p.Kind == kind && (pred == nil || pred(p)) {
			out = append(out, p)
		}
	}
	return out
}

func blobText(content string) string {
	s := h(content)
	return fmt.Sprintf("sha256:%x", s[:])
}

func TestCleanHistoryPasses(t *testing.T) {
	e := newEnv(t)
	e.history()

	full := e.run(verify.Options{Full: true, Seed: 7})
	wantOK(t, full)
	if full.Mode != "full" {
		t.Fatalf("mode %q", full.Mode)
	}
	content := full.Check(verify.CheckContent)
	if content.Total == 0 || content.Checked != content.Total {
		t.Fatalf("full content checked %d of %d", content.Checked, content.Total)
	}
	audit := full.Check(verify.CheckAudit)
	if audit.Checked == 0 || audit.Checked != audit.Total {
		t.Fatalf("audit checked %d of %d", audit.Checked, audit.Total)
	}
	// Full rebuilds the sampled versions and checks every interval row.
	tree := full.Check(verify.CheckTree)
	if tree.Total != e.head || tree.Checked != int64(len(tree.Versions)) || len(tree.Versions) != verify.DefaultVersions {
		t.Fatalf("full tree checked %d of %d (head %d), versions %v", tree.Checked, tree.Total, e.head, tree.Versions)
	}

	sample := e.run(verify.Options{Seed: 7})
	wantOK(t, sample)
	if c := sample.Check(verify.CheckContent); c.Checked != 1 {
		t.Fatalf("1%% of %d blobs should read 1, read %d", c.Total, c.Checked)
	}
	tree = sample.Check(verify.CheckTree)
	if tree.Checked != int64(len(tree.Versions)) || tree.Versions[len(tree.Versions)-1] != e.head {
		t.Fatalf("sample tree versions %v (head %d)", tree.Versions, e.head)
	}
	if !strings.HasPrefix(sample.Summary, "hum verify OK") {
		t.Fatalf("summary %q", sample.Summary)
	}

	// every version, sampled mode
	all := e.run(verify.Options{Versions: -1, Seed: 1})
	wantOK(t, all)
	if got := all.Check(verify.CheckTree).Checked; got != e.head {
		t.Fatalf("Versions -1 checked %d of %d", got, e.head)
	}
}

func TestCorruptObject(t *testing.T) {
	e := newEnv(t)
	e.history()
	// Same length, different bytes, and a missing object.
	if err := os.WriteFile(e.objectFile("a2\n"), []byte("XX\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.objectFile("d1\n")); err != nil {
		t.Fatal(err)
	}
	rep := e.run(verify.Options{Full: true, Seed: 3})
	if rep.OK || rep.Check(verify.CheckContent).Status != verify.StatusFailed {
		t.Fatalf("corrupt object not reported:\n%s", dump(t, rep))
	}
	if ps := findProblem(rep, verify.CheckContent, verify.ProblemHashMismatch, func(p verify.Problem) bool { return p.Blob == blobText("a2\n") }); len(ps) != 1 {
		t.Fatalf("want sha256_mismatch for a2:\n%s", dump(t, rep))
	}
	if ps := findProblem(rep, verify.CheckContent, verify.ProblemObjectMissing, func(p verify.Problem) bool { return p.Blob == blobText("d1\n") }); len(ps) != 1 {
		t.Fatalf("want object_missing for d1:\n%s", dump(t, rep))
	}
	if n := len(rep.Check(verify.CheckContent).Problems); n != 2 {
		t.Fatalf("want exactly 2 content problems, got %d:\n%s", n, dump(t, rep))
	}
	// The other checks do not read content and stay green.
	for _, name := range []string{verify.CheckAudit, verify.CheckTree} {
		if c := rep.Check(name); c.Status != verify.StatusOK {
			t.Fatalf("%s: %s\n%s", name, c.Status, dump(t, rep))
		}
	}
	if !strings.Contains(rep.Summary, "FAILED") || !strings.Contains(rep.Summary, "content: 2 problem(s)") {
		t.Fatalf("summary %q", rep.Summary)
	}

	// A longer object is a size mismatch as well.
	if err := os.WriteFile(e.objectFile("b2\n"), []byte("b2 and more\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep = e.run(verify.Options{Full: true, Checks: []string{verify.CheckContent}})
	if ps := findProblem(rep, verify.CheckContent, verify.ProblemSizeMismatch, func(p verify.Problem) bool { return p.Blob == blobText("b2\n") }); len(ps) != 1 {
		t.Fatalf("want size_mismatch for b2:\n%s", dump(t, rep))
	}
}

// Sampling: a corrupt object is found when the ratio covers it, and a fixed
// seed picks the same blobs every time.
func TestSampleReproducible(t *testing.T) {
	e := newEnv(t)
	var ch []core.Change
	for i := 0; i < 40; i++ {
		ch = append(ch, add(fmt.Sprintf("/kb/many/f%02d.txt", i), fmt.Sprintf("content %d\n", i)))
	}
	e.commit(ch...)
	for i := 0; i < 6; i++ {
		e.commit(modify(fmt.Sprintf("/kb/many/f%02d.txt", i), fmt.Sprintf("content %d\n", i), fmt.Sprintf("content %d v2\n", i)))
	}
	// Break every object: each sampled blob then shows up as a problem, so
	// the problem list is the sample.
	for i := 0; i < 40; i++ {
		cs := []string{fmt.Sprintf("content %d\n", i)}
		if i < 6 {
			cs = append(cs, fmt.Sprintf("content %d v2\n", i))
		}
		for _, c := range cs {
			if err := os.WriteFile(e.objectFile(c), []byte("broken"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	opts := verify.Options{Ratio: 0.2, Seed: 42, Versions: 3, Checks: []string{verify.CheckContent, verify.CheckTree}}
	a, b := e.run(opts), e.run(opts)
	ca, cb := a.Check(verify.CheckContent), b.Check(verify.CheckContent)
	if ca.Total < 40 {
		t.Fatalf("total %d", ca.Total)
	}
	want := int64((ca.Total*2 + 9) / 10) // ceil(0.2 * total)
	if ca.Checked != want {
		t.Fatalf("checked %d, want ceil(0.2*%d)=%d", ca.Checked, ca.Total, want)
	}
	if !reflect.DeepEqual(sampled(ca), sampled(cb)) {
		t.Fatalf("same seed, different sample:\n%v\n%v", sampled(ca), sampled(cb))
	}
	if !reflect.DeepEqual(a.Check(verify.CheckTree).Versions, b.Check(verify.CheckTree).Versions) {
		t.Fatalf("same seed, different versions: %v %v", a.Check(verify.CheckTree).Versions, b.Check(verify.CheckTree).Versions)
	}
	if a.Seed != 42 || !strings.Contains(a.Summary, "seed 42") {
		t.Fatalf("seed not recorded: %d %q", a.Seed, a.Summary)
	}
	// Some other seed picks another sample.
	differs := false
	for seed := int64(1); seed <= 5 && !differs; seed++ {
		o := opts
		o.Seed = seed
		differs = !reflect.DeepEqual(sampled(e.run(o).Check(verify.CheckContent)), sampled(ca))
	}
	if !differs {
		t.Fatal("five other seeds all picked the same sample")
	}
	// Seed 0 picks one and reports it; rerunning with it repeats the sample.
	r0 := e.run(verify.Options{Ratio: 0.2, Checks: []string{verify.CheckContent}})
	if r0.Seed == 0 {
		t.Fatal("random seed not recorded")
	}
	again := e.run(verify.Options{Ratio: 0.2, Seed: r0.Seed, Checks: []string{verify.CheckContent}})
	if !reflect.DeepEqual(sampled(r0.Check(verify.CheckContent)), sampled(again.Check(verify.CheckContent))) {
		t.Fatal("rerun with the recorded seed picked another sample")
	}
	// Full reads all of them.
	full := e.run(verify.Options{Full: true, Checks: []string{verify.CheckContent}})
	if c := full.Check(verify.CheckContent); c.Checked != c.Total || int64(len(sampled(c))) != c.Total {
		t.Fatalf("full: checked %d, broken blobs %d, total %d", c.Checked, len(sampled(c)), c.Total)
	}
}

// sampled lists the distinct blobs with problems, in report order (a broken
// object can give a size and a hash problem).
func sampled(c *verify.Check) []string {
	var out []string
	for _, p := range c.Problems {
		if len(out) == 0 || out[len(out)-1] != p.Blob {
			out = append(out, p.Blob)
		}
	}
	return out
}

func TestCorruptPathVersions(t *testing.T) {
	e := newEnv(t)
	seqs := e.history()

	// Live interval of /kb/a.md points at other content.
	b1 := h("b1\n")
	e.exec(`UPDATE path_versions SET blob = $1 WHERE ref_id = 1 AND to_seq IS NULL
	          AND path_id = (SELECT path_id FROM paths WHERE path = '/kb/a.md' AND NOT is_dir)`, b1[:])

	for _, full := range []bool{false, true} {
		rep := e.run(verify.Options{Full: full, Seed: 99})
		ps := findProblem(rep, verify.CheckTree, verify.ProblemBlobMismatch, func(p verify.Problem) bool {
			return p.Path == "/kb/a.md" && p.Seq == e.head
		})
		if len(ps) != 1 {
			t.Fatalf("full=%v: want blob_mismatch at %d /kb/a.md:\n%s", full, e.head, dump(t, rep))
		}
		for _, p := range rep.Check(verify.CheckTree).Problems {
			if p.Path != "/kb/a.md" {
				t.Fatalf("full=%v: unexpected problem %+v", full, p)
			}
		}
		if full {
			// The interval check names where the bad interval starts.
			if ps := findProblem(rep, verify.CheckTree, verify.ProblemOpenWithout, func(p verify.Problem) bool {
				return p.Path == "/kb/a.md" && p.Seq == seqs["modify"]
			}); len(ps) != 1 {
				t.Fatalf("want interval_without_change at %d:\n%s", seqs["modify"], dump(t, rep))
			}
		}
		if c := rep.Check(verify.CheckAudit); c.Status != verify.StatusOK {
			t.Fatalf("audit should not see interval tables: %s", dump(t, rep))
		}
	}
}

func TestCorruptPathVersionsHistory(t *testing.T) {
	e := newEnv(t)
	seqs := e.history()
	// The deleted file's interval is reopened: it stays "live" after its delete.
	e.exec(`UPDATE path_versions SET to_seq = NULL WHERE ref_id = 1 AND to_seq IS NOT NULL
	          AND path_id = (SELECT path_id FROM paths WHERE path = '/kb/docs/deep/c.md' AND NOT is_dir)`)
	// A historical interval gets another mode; only version "add" sees it.
	e.exec(`UPDATE path_versions SET mode = 2 WHERE ref_id = 1 AND from_seq = $1
	          AND path_id = (SELECT path_id FROM paths WHERE path = '/kb/a.md' AND NOT is_dir)`, seqs["add"])

	rep := e.run(verify.Options{Versions: -1, Seed: 5, Checks: []string{verify.CheckTree}})
	if ps := findProblem(rep, verify.CheckTree, verify.ProblemModeMismatch, func(p verify.Problem) bool {
		return p.Path == "/kb/a.md"
	}); len(ps) != 1 || ps[0].Seq != seqs["add"] {
		t.Fatalf("want one mode_mismatch at %d:\n%s", seqs["add"], dump(t, rep))
	}
	extra := findProblem(rep, verify.CheckTree, verify.ProblemFileExtra, func(p verify.Problem) bool { return p.Path == "/kb/docs/deep/c.md" })
	if len(extra) == 0 || extra[0].Seq != seqs["delete"] {
		t.Fatalf("want file_extra from %d on:\n%s", seqs["delete"], dump(t, rep))
	}
	if int64(len(extra)) != e.head-seqs["delete"]+1 {
		t.Fatalf("file_extra at %d versions, want %d", len(extra), e.head-seqs["delete"]+1)
	}

	full := e.run(verify.Options{Full: true, Versions: 1, Checks: []string{verify.CheckTree}})
	if ps := findProblem(full, verify.CheckTree, verify.ProblemChangeNoClose, func(p verify.Problem) bool {
		return p.Path == "/kb/docs/deep/c.md" && p.Seq == seqs["delete"]
	}); len(ps) != 1 {
		t.Fatalf("full: want change_without_close at %d:\n%s", seqs["delete"], dump(t, full))
	}
	if ps := findProblem(full, verify.CheckTree, verify.ProblemOpenWithout, func(p verify.Problem) bool {
		return p.Path == "/kb/a.md" && p.Seq == seqs["add"]
	}); len(ps) != 1 {
		t.Fatalf("full: want interval_without_change at %d:\n%s", seqs["add"], dump(t, full))
	}
}

func TestCorruptDirVersions(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.exec(`UPDATE dir_versions SET live_children = live_children + 1 WHERE ref_id = 1 AND to_seq IS NULL
	          AND dir_id = (SELECT path_id FROM paths WHERE path = '/kb/docs' AND is_dir)`)
	rep := e.run(verify.Options{Seed: 1, Checks: []string{verify.CheckTree}})
	if ps := findProblem(rep, verify.CheckTree, verify.ProblemDirCount, func(p verify.Problem) bool {
		return p.Path == "/kb/docs" && p.Seq == e.head
	}); len(ps) != 1 {
		t.Fatalf("want dir_children_mismatch:\n%s", dump(t, rep))
	}
}

func TestCorruptAudit(t *testing.T) {
	e := newEnv(t)
	e.history()
	var id int64
	if err := e.pool.QueryRow(e.ctx, `SELECT id FROM audit_log ORDER BY id OFFSET 2 LIMIT 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE audit_log SET target = target || '-tampered' WHERE id = $1`, id)
	rep := e.run(verify.Options{Seed: 1})
	c := rep.Check(verify.CheckAudit)
	if rep.OK || c.Status != verify.StatusFailed || len(c.Problems) != 1 {
		t.Fatalf("tampered audit row not reported:\n%s", dump(t, rep))
	}
	if p := c.Problems[0]; p.Kind != verify.ProblemContentChanged || p.AuditID != id || p.Chain != "audit" {
		t.Fatalf("want content_changed at audit id %d, got %+v", id, p)
	}
	if !strings.Contains(rep.Summary, fmt.Sprintf("audit id %d", id)) {
		t.Fatalf("summary %q", rep.Summary)
	}
	for _, name := range []string{verify.CheckContent, verify.CheckTree} {
		if rep.Check(name).Status != verify.StatusOK {
			t.Fatalf("%s should stay ok:\n%s", name, dump(t, rep))
		}
	}
}

func TestCorruptChangeset(t *testing.T) {
	e := newEnv(t)
	seqs := e.history()
	e.exec(`UPDATE changesets SET message = message || ' (edited)' WHERE ref_id = 1 AND seq = $1`, seqs["delete"])
	rep := e.run(verify.Options{Seed: 1, Checks: []string{verify.CheckAudit}})
	c := rep.Check(verify.CheckAudit)
	if len(c.Problems) != 1 {
		t.Fatalf("edited changeset not reported:\n%s", dump(t, rep))
	}
	if p := c.Problems[0]; p.Kind != verify.ProblemContentChanged || p.Chain != "main" || p.Seq != seqs["delete"] {
		t.Fatalf("want content_changed main@%d, got %+v", seqs["delete"], p)
	}
}

// zstd blobs (none written in v0.1) cannot be decoded here: only the stored
// length is checked and they are counted as skipped. A run with skipped
// blobs fails unless AllowSkip, and says so first.
func TestCompressedBlobSkipped(t *testing.T) {
	e := newEnv(t)
	e.history()
	sum := h("compressed\n")
	stored := []byte("pretend-zstd")
	if err := e.objs.Put(e.ctx, store.BlobKey(1, sum, true), int64(len(stored)), strings.NewReader(string(stored))); err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
	  VALUES ($1, 1, 11, $2, 1, $3, true, now())`, sum[:], len(stored), make([]byte, 20))

	rep := e.run(verify.Options{Full: true, Checks: []string{verify.CheckContent}})
	c := rep.Check(verify.CheckContent)
	if rep.OK || c.Status != verify.StatusFailed || c.Skipped != 1 || c.Checked != c.Total-1 || len(c.Problems) != 0 || c.Note == "" {
		t.Fatalf("compressed blob must fail by default:\n%s", dump(t, rep))
	}
	if rep.Skipped != 1 || !strings.HasPrefix(rep.Summary, "hum verify FAILED (1 blob(s) could not be decoded and were not hash-checked") {
		t.Fatalf("summary must lead with the skipped count: %q", rep.Summary)
	}

	rep = e.run(verify.Options{Full: true, AllowSkip: true, Checks: []string{verify.CheckContent}})
	c = rep.Check(verify.CheckContent)
	if !rep.OK || c.Status != verify.StatusOK || c.Skipped != 1 {
		t.Fatalf("AllowSkip should pass:\n%s", dump(t, rep))
	}
	if !strings.HasPrefix(rep.Summary, "hum verify OK (1 blob(s) could not be decoded") || !strings.Contains(rep.Summary, "allow-skip") {
		t.Fatalf("summary %q", rep.Summary)
	}
	// AllowSkip does not hide real problems.
	if err := os.WriteFile(e.objectFile("a2\n"), []byte("XX\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep = e.run(verify.Options{Full: true, AllowSkip: true, Checks: []string{verify.CheckContent}})
	if rep.OK || len(findProblem(rep, verify.CheckContent, verify.ProblemHashMismatch, nil)) != 1 {
		t.Fatalf("AllowSkip hid a corrupt object:\n%s", dump(t, rep))
	}
	if err := os.WriteFile(e.objectFile("a2\n"), []byte("a2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A truncated compressed object is still caught by its stored length.
	if err := e.objs.Put(e.ctx, store.BlobKey(1, sum, true), 3, strings.NewReader("pre")); err != nil {
		t.Fatal(err)
	}
	rep = e.run(verify.Options{Full: true, AllowSkip: true, Checks: []string{verify.CheckContent}})
	if ps := findProblem(rep, verify.CheckContent, verify.ProblemSizeMismatch, nil); len(ps) != 1 || ps[0].Blob != blobText("compressed\n") {
		t.Fatalf("truncated compressed blob:\n%s", dump(t, rep))
	}
}

func TestOptions(t *testing.T) {
	ctx := context.Background()
	if _, err := verify.Run(ctx, nil, nil, verify.Options{}); err == nil {
		t.Fatal("nil pool accepted")
	}
	e := newEnv(t)
	for _, o := range []verify.Options{{Ratio: 1.5}, {Ratio: -0.1}, {Checks: []string{"nope"}}} {
		if _, err := verify.Run(ctx, e.pool, e.objs, o); err == nil {
			t.Fatalf("options %+v accepted", o)
		}
	}
	// An empty deployment passes; no object store makes content an error.
	wantOK(t, e.run(verify.Options{}))
	rep, err := verify.Run(ctx, e.pool, nil, verify.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || rep.Check(verify.CheckContent).Status != verify.StatusError {
		t.Fatalf("missing object store not an error:\n%s", dump(t, rep))
	}
	// Unknown line.
	rep = e.run(verify.Options{Ref: "release/none", Checks: []string{verify.CheckTree}})
	if ps := findProblem(rep, verify.CheckTree, verify.ProblemRefMissing, nil); len(ps) != 1 {
		t.Fatalf("missing ref not reported:\n%s", dump(t, rep))
	}
}
