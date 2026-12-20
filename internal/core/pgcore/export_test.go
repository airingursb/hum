package pgcore

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func (e *env) exportState(repo string) (seq int64, sha *core.SHA1, version *int16, trees map[string]int) {
	e.t.Helper()
	var raw []byte
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT COALESCE(last_exported_seq, 0), last_exported_sha, export_rule_version FROM repos WHERE name = $1`, repo).
		Scan(&seq, &raw, &version))
	if len(raw) == 20 {
		var s core.SHA1
		copy(s[:], raw)
		sha = &s
	}
	rows, err := e.pool.Query(e.ctx, `SELECT p.path, t.entries FROM export_trees t JOIN paths p ON p.path_id = t.dir_id`)
	must(e.t, err)
	defer rows.Close()
	trees = map[string]int{}
	for rows.Next() {
		var p string
		var n int
		must(e.t, rows.Scan(&p, &n))
		trees[p] = n
	}
	return seq, sha, version, trees
}

func TestRecordExport(t *testing.T) {
	e := newEnv(t)
	e.importChain()
	snap, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"), core.ImportSource{})
	must(t, err)
	e.repo("ops")
	a := e.agent("/kb/", "/ops/")
	m2 := e.commit(a, put("/kb/new.md", "n\n"))
	m3 := e.commit(a, put("/kb/docs/x.md", "x\n"))
	m4 := e.commit(a, put("/ops/o.md", "o\n"))
	if snap.Seq != 1 || m2.Seq != 2 || m3.Seq != 3 || m4.Seq != 4 {
		t.Fatalf("seqs %d %d %d %d", snap.Seq, m2.Seq, m3.Seq, m4.Seq)
	}

	e1 := core.ExportRecord{Repo: "kb", Seq: 2, CommitSHA: fakeSHA("e1"), RootTreeSHA: fakeSHA("r1"),
		TreeEntries: map[string]int{"/kb/": 4}, Pushed: true, SkippedThrough: 2}
	must(t, e.svc.RecordExport(e.ctx, e1))
	seq, sha, ver, trees := e.exportState("kb")
	if seq != 2 || sha == nil || *sha != fakeSHA("e1") || ver == nil || *ver != 1 || len(trees) != 1 || trees["/kb"] != 4 {
		t.Fatalf("after e1: %d %v %v %v", seq, sha, ver, trees)
	}
	got, err := e.svc.ResolveGit(e.ctx, a, "kb", shaHex(fakeSHA("e1")))
	must(t, err)
	if got.Ref != "main" || got.Seq != 2 || got.Relation != core.GitExported {
		t.Fatalf("resolve e1 %+v", got)
	}
	// replay is a no-op; another commit for an exported seq is refused
	must(t, e.svc.RecordExport(e.ctx, e1))
	bad := e1
	bad.CommitSHA = fakeSHA("other")
	wantCode(t, e.svc.RecordExport(e.ctx, bad), apierr.InvalidArgument)
	// the commit id of an imported commit cannot be reused
	bad = core.ExportRecord{Repo: "kb", Seq: 3, CommitSHA: fakeSHA("c2"), SkippedThrough: 3}
	wantCode(t, e.svc.RecordExport(e.ctx, bad), apierr.AlreadyExists)

	// main@3 adds a subdirectory; main@4 touched only /ops/, so the exporter
	// examined it too (SkippedThrough)
	e2 := core.ExportRecord{Repo: "kb", Seq: 3, CommitSHA: fakeSHA("e2"), RootTreeSHA: fakeSHA("r2"),
		ChangedTrees: map[string]core.SHA1{"/kb/docs/": fakeSHA("t-docs"), "/kb/": fakeSHA("r2")},
		TreeEntries:  map[string]int{"/kb/docs/": 1, "/kb/": 5}, SkippedThrough: 4}
	must(t, e.svc.RecordExport(e.ctx, e2))
	seq, sha, _, trees = e.exportState("kb")
	if seq != 4 || *sha != fakeSHA("e2") || trees["/kb/docs"] != 1 || trees["/kb"] != 5 {
		t.Fatalf("after e2: %d %v %v", seq, sha, trees)
	}
	// the directory goes away again at main@5: zero sha drops its row; the
	// root keeps its entry count when TreeEntries does not give one
	e.commit(a, core.Change{Path: "/kb/docs/x.md", Op: core.OpDelete, BaseBlob: e.blobOf(a, "/kb/docs/x.md")})
	e3 := core.ExportRecord{Repo: "kb", Seq: 5, CommitSHA: fakeSHA("e3"), RootTreeSHA: fakeSHA("r3"),
		ChangedTrees: map[string]core.SHA1{"/kb/docs/": {}}, SkippedThrough: 5}
	must(t, e.svc.RecordExport(e.ctx, e3))
	_, _, _, trees = e.exportState("kb")
	if _, ok := trees["/kb/docs"]; ok || trees["/kb"] != 5 {
		t.Fatalf("after e3: %v", trees)
	}
	var root []byte
	must(t, e.pool.QueryRow(e.ctx, `SELECT t.tree_sha1 FROM export_trees t JOIN paths p ON p.path_id = t.dir_id WHERE p.path = '/kb'`).Scan(&root))
	if string(root) != string(shaBytes("r3")) {
		t.Fatal("root tree not updated from RootTreeSHA")
	}

	// progress only: main@6 touched only /ops/
	e.commit(a, put("/ops/p.md", "p\n"))
	must(t, e.svc.RecordExport(e.ctx, core.ExportRecord{Repo: "kb", SkippedThrough: 6}))
	seq, sha, _, _ = e.exportState("kb")
	if seq != 6 || *sha != fakeSHA("e3") {
		t.Fatalf("progress: %d %v", seq, sha)
	}
	wantCode(t, e.svc.RecordExport(e.ctx, core.ExportRecord{Repo: "kb", SkippedThrough: 5}), apierr.InvalidArgument)
	// an old commit recorded again later changes nothing
	must(t, e.svc.RecordExport(e.ctx, e1))
	if seq, _, _, _ = e.exportState("kb"); seq != 6 {
		t.Fatalf("replay moved progress back to %d", seq)
	}

	// refused records leave nothing behind
	e.commit(a, put("/kb/z.md", "z\n"))
	for _, rec := range []core.ExportRecord{
		{Repo: "kb", Seq: 7, CommitSHA: fakeSHA("e4"), SkippedThrough: 7, RuleVersion: 2},
		{Repo: "kb", Seq: 7, CommitSHA: fakeSHA("e4"), SkippedThrough: 7, ChangedTrees: map[string]core.SHA1{"/kb/nope/": fakeSHA("t")}},
		{Repo: "kb", Seq: 7, CommitSHA: fakeSHA("e4"), SkippedThrough: 7, ChangedTrees: map[string]core.SHA1{"/ops/": fakeSHA("t")}},
		{Repo: "kb", Seq: 7, CommitSHA: fakeSHA("e4"), SkippedThrough: 9},
	} {
		wantCode(t, e.svc.RecordExport(e.ctx, rec), apierr.InvalidArgument)
	}
	wantCode(t, e.svc.RecordExport(e.ctx, core.ExportRecord{Repo: "nope", Seq: 7, CommitSHA: fakeSHA("e4")}), apierr.NotFound)
	if _, err := e.svc.ResolveGit(e.ctx, a, "kb", shaHex(fakeSHA("e4"))); err == nil {
		t.Fatal("refused record left a git_map row")
	}
	must(t, e.svc.RecordExport(e.ctx, core.ExportRecord{Repo: "kb", Seq: 7, CommitSHA: fakeSHA("e4"), SkippedThrough: 7, RuleVersion: 1}))
}

func (e *env) blobOf(c core.Caller, path string) *core.Hash {
	e.t.Helper()
	f := e.read(c, "main", path)
	if !f.Exists {
		e.t.Fatalf("%s does not exist", path)
	}
	return &f.Blob
}
