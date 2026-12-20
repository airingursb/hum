package backup

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// world is one hum database plus the service on it.
type world struct {
	t    *testing.T
	ctx  context.Context
	db   *pgtest.DB
	svc  *pgcore.Service
	root core.Caller
}

func newWorld(t *testing.T, db *pgtest.DB, objects core.ObjectStore) *world {
	t.Helper()
	svc, err := pgcore.New(pgcore.Config{Pool: db.Pool, Objects: objects, Merger: merge.Merger{}})
	if err != nil {
		t.Fatal(err)
	}
	return &world{t: t, ctx: context.Background(), db: db, svc: svc}
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) auth(secret string) core.Caller {
	w.t.Helper()
	c, err := w.svc.Authenticate(w.ctx, secret)
	w.must(err)
	return c
}

func (w *world) agent(paths ...string) (core.Caller, core.IssuedKey) {
	w.t.Helper()
	k, err := w.svc.IssueKey(w.ctx, w.root, core.IssueKeyRequest{Name: "agent", Kind: core.KeyService, Paths: paths,
		Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	w.must(err)
	return w.auth(k.Secret), k
}

func put(path, content string) core.Change {
	return core.Change{Path: path, Op: core.OpAdd, Content: []byte(content)}
}

func modify(path, base, content string) core.Change {
	h := core.Hash(sha256.Sum256([]byte(base)))
	return core.Change{Path: path, Op: core.OpModify, BaseBlob: &h, Content: []byte(content)}
}

func del(path, base string) core.Change {
	h := core.Hash(sha256.Sum256([]byte(base)))
	return core.Change{Path: path, Op: core.OpDelete, BaseBlob: &h}
}

func chmod(path, base string, m core.Mode) core.Change {
	h := core.Hash(sha256.Sum256([]byte(base)))
	return core.Change{Path: path, Op: core.OpChmod, BaseBlob: &h, Mode: m}
}

// draft opens a draft and writes the changes.
func (w *world) draft(c core.Caller, title string, ch ...core.Change) (string, int) {
	w.t.Helper()
	d, err := w.svc.OpenDraft(w.ctx, c, core.OpenDraftRequest{Title: title})
	w.must(err)
	r, err := w.svc.WriteChanges(w.ctx, c, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 0, Changes: ch})
	w.must(err)
	return d.Draft.ID, r.Rev
}

func (w *world) commit(c core.Caller, ch ...core.Change) int64 {
	w.t.Helper()
	id, rev := w.draft(c, "commit", ch...)
	m, err := w.svc.Merge(w.ctx, c, core.MergeRequest{DraftID: id, Rev: rev})
	w.must(err)
	return m.Seq
}

func (w *world) blob(content string) *core.Hash {
	w.t.Helper()
	info, err := w.svc.PutBlob(w.ctx, 1, int64(len(content)), strings.NewReader(content))
	w.must(err)
	return &info.SHA256
}

func fakeSHA(s string) core.SHA1 { return sha1.Sum([]byte(s)) }

func (w *world) imported(sha string, parents []string, files ...core.ImportedFile) core.ImportedChangeset {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Add(time.Duration(len(sha)) * time.Hour)
	req := core.ImportedChangeset{Repo: "docs", GitSHA: fakeSHA(sha), TreeSHA: fakeSHA("tree " + sha),
		AuthorName: "Ann", AuthorEmail: "ann@example.com", AuthorTime: at, AuthorTZ: 480,
		CommitterName: "Ann", CommitterEmail: "ann@example.com", CommitterTime: at.Add(time.Minute), CommitterTZ: -300,
		RawMessage: []byte(sha + " subject  \r\n\r\nbody line\n"), Files: files}
	for _, p := range parents {
		req.Parents = append(req.Parents, fakeSHA(p))
	}
	return req
}

// secrets keeps the plaintext keys so the restored database can be checked
// with the same keys.
type secrets struct {
	root, a, b, revoked string
}

// buildHistory writes the first part of the history into w.
func buildHistory(t *testing.T, w *world) secrets {
	t.Helper()
	var s secrets
	issued, err := w.svc.Bootstrap(w.ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	w.must(err)
	s.root = issued.Secret
	w.root = w.auth(s.root)
	for _, r := range []string{"kb", "app", "docs"} {
		_, err := w.svc.CreateRepo(w.ctx, w.root, core.CreateRepoRequest{Name: r})
		w.must(err)
	}
	a, ka := w.agent("/kb/", "/app/")
	b, kb := w.agent("/kb/")
	s.a, s.b = ka.Secret, kb.Secret

	// plain merges, nested directories, a config file, a mode change
	w.commit(a, put("/kb/x.md", "base\n"), put("/kb/deep/a/b/c.md", "c\n"), put("/kb/deep/a/d.md", "d\n"), put("/app/main.go", "package main\n"))
	// changing retention needs an admin key
	w.commit(w.root, put("/app/.hum/merge.yaml", "rules:\n  - paths: [\"**/*.log\"]\n    strategy: append\nretention:\n  - paths: [\"state/**\"]\n    keep_versions: 3\n"),
		put("/app/run.sh", "#!/bin/sh\n"))
	w.commit(a, chmod("/app/run.sh", "#!/bin/sh\n", core.ModeExec), modify("/app/main.go", "package main\n", "package main\n\nfunc main() {}\n"))
	// deleting the only file of a/b closes /kb/deep/a/b and changes /kb/deep/a
	w.commit(b, del("/kb/deep/a/b/c.md", "c\n"))
	// a name that comes back with another case (same name_fold)
	w.commit(b, put("/kb/Readme.md", "r\n"))
	w.commit(b, del("/kb/Readme.md", "r\n"))
	w.commit(b, put("/kb/README.md", "r\n"))

	// concurrent merges from several agents
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := a
			if i%2 == 1 {
				c = b
			}
			d, err := w.svc.OpenDraft(w.ctx, c, core.OpenDraftRequest{Title: fmt.Sprintf("conc %d", i)})
			if err != nil {
				errs <- err
				return
			}
			r, err := w.svc.WriteChanges(w.ctx, c, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{
				put(fmt.Sprintf("/kb/conc/%d/f.md", i), fmt.Sprintf("file %d\n", i)), put(fmt.Sprintf("/kb/conc/all-%d.md", i), "same\n")}})
			if err != nil {
				errs <- err
				return
			}
			// REF_MOVED means "merge again" (7.4); clients retry it.
			for try := 0; ; try++ {
				_, err := w.svc.Merge(w.ctx, c, core.MergeRequest{DraftID: d.Draft.ID, Rev: r.Rev})
				var ce *core.Error
				if err != nil && errors.As(err, &ce) && ce.Code == apierr.RefMoved && try < 20 {
					continue
				}
				if err != nil {
					errs <- err
				}
				return
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent merge: %v", err)
	}

	// git import of docs: legacy line, side commit, then snapshot onto main
	_, err = w.svc.EnsureLegacyRef(w.ctx, w.root, "docs")
	w.must(err)
	c3 := w.imported("c3", []string{"c2", "s1"}, core.ImportedFile{Path: "/docs/guide/b.md", Op: core.OpAdd, Blob: w.blob("b\n"), Mode: core.ModeFile})
	c3.SideCommits = []core.SHA1{fakeSHA("s1")}
	c3.SideCommitMeta = []core.GitCommitMeta{{GitSHA: fakeSHA("s1"), TreeSHA: fakeSHA("tree s1"), Parents: []core.SHA1{fakeSHA("c1")},
		AuthorName: "Bo", AuthorEmail: "bo@example.com", AuthorTime: time.Unix(1700000000, 0), CommitterName: "Bo",
		CommitterEmail: "bo@example.com", CommitterTime: time.Unix(1700000000, 0), RawMessage: []byte("side\n"), ExtraHeaders: []byte("gpgsig x\n")}}
	for _, st := range []core.ImportedChangeset{
		w.imported("c1", nil, core.ImportedFile{Path: "/docs/a.md", Op: core.OpAdd, Blob: w.blob("a1\n"), Mode: core.ModeFile},
			core.ImportedFile{Path: "/docs/tools/x.sh", Op: core.OpAdd, Blob: w.blob("x\n"), Mode: core.ModeExec}),
		w.imported("c2", []string{"c1"}, core.ImportedFile{Path: "/docs/a.md", Op: core.OpModify, Blob: w.blob("a2\n"), Mode: core.ModeFile},
			core.ImportedFile{Path: "/docs/tools/x.sh", Op: core.OpDelete},
			core.ImportedFile{Path: "/docs/link", Op: core.OpAdd, Blob: w.blob("a.md"), Mode: core.ModeSymlink}),
		c3,
	} {
		_, err := w.svc.AppendImported(w.ctx, w.root, st)
		w.must(err)
	}
	_, err = w.svc.SnapshotToMain(w.ctx, w.root, "docs", fakeSHA("c3"), core.ImportSource{})
	w.must(err)

	// an open draft with content, a conflicted draft, an abandoned draft
	w.draft(a, "open", put("/kb/wip.md", "wip\n"), modify("/kb/x.md", "base\n", "wip x\n"))
	da, ra := w.draft(a, "A", modify("/kb/x.md", "base\n", "mine a\n"))
	db, rb := w.draft(b, "B", modify("/kb/x.md", "base\n", "mine b\n"))
	_, err = w.svc.Merge(w.ctx, a, core.MergeRequest{DraftID: da, Rev: ra})
	w.must(err)
	_, err = w.svc.Merge(w.ctx, b, core.MergeRequest{DraftID: db, Rev: rb})
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.MergeConflict {
		t.Fatalf("want MERGE_CONFLICT, got %v", err)
	}
	gone, _ := w.draft(b, "gone", put("/kb/gone.md", "g\n"))
	_, err = w.svc.Abandon(w.ctx, b, gone, nil)
	w.must(err)

	// a revoked key
	_, kr := w.agent("/kb/")
	s.revoked = kr.Secret
	_, err = w.svc.RevokeKey(w.ctx, w.root, kr.Info.KeyID, "leaked", nil)
	w.must(err)
	return s
}

// tableDump is a stable digest of a table's rows.
func tableDump(t *testing.T, pool *pgxpool.Pool, table string) string {
	t.Helper()
	var n int64
	var sum string
	err := pool.QueryRow(context.Background(), `SELECT count(*), COALESCE(md5(string_agg(x, E'\n' ORDER BY x)), '')
	  FROM (SELECT row_to_json(t)::text AS x FROM `+table+` t) s`).Scan(&n, &sum)
	if err != nil {
		t.Fatalf("dump %s: %v", table, err)
	}
	return fmt.Sprintf("%d rows %s", n, sum)
}

type entry struct {
	blob core.Hash
	mode core.Mode
	size int64
}

// walk lists every file of version recursively through the read path.
func (w *world) walk(version string) map[string]entry {
	w.t.Helper()
	out := map[string]entry{}
	var rec func(dir string)
	rec = func(dir string) {
		cursor := ""
		for {
			p, err := w.svc.ListTree(w.ctx, w.root, core.ListTreeRequest{Version: version, Path: dir, Page: core.Page{Cursor: cursor, Limit: 1000}})
			w.must(err)
			for _, e := range p.Entries {
				if e.Type == core.EntryDir {
					rec(dir + e.Name + "/")
				} else {
					out[dir+e.Name] = entry{e.Blob, e.Mode, e.Size}
				}
			}
			if p.NextCursor == "" {
				return
			}
			cursor = p.NextCursor
		}
	}
	rec("/")
	return out
}

func lines(t *testing.T, pool *pgxpool.Pool) map[string]int64 {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT name, head_seq FROM refs`)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for rows.Next() {
		var n string
		var h int64
		if err := rows.Scan(&n, &h); err != nil {
			t.Fatal(err)
		}
		out[n] = h
	}
	return out
}

// compare checks dst against src: every exported table row for row, the
// recomputed interval tables row for row, every version's tree through the
// read path, the content of every head file, the audit and changeset chains
// and the keys.
func compare(t *testing.T, src, dst *world, s secrets) {
	t.Helper()
	for _, tb := range tables {
		if a, b := tableDump(t, src.db.Pool, tb.name), tableDump(t, dst.db.Pool, tb.name); a != b {
			t.Errorf("table %s: source %s, restored %s", tb.name, a, b)
		}
	}
	for _, tb := range []string{"path_versions", "dir_versions"} {
		if a, b := tableDump(t, src.db.Pool, tb), tableDump(t, dst.db.Pool, tb); a != b {
			t.Errorf("recomputed %s differs: source %s, restored %s", tb, a, b)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	dst.root = dst.auth(s.root)
	heads := lines(t, src.db.Pool)
	if len(heads) < 2 {
		t.Fatalf("want main and a legacy line, got %v", heads)
	}
	versions := 0
	for name, head := range heads {
		for n := int64(1); n <= head; n++ {
			v := fmt.Sprintf("%s@%d", name, n)
			a, b := src.walk(v), dst.walk(v)
			if fmt.Sprint(sorted(a)) != fmt.Sprint(sorted(b)) {
				t.Fatalf("%s: tree differs\nsource   %v\nrestored %v", v, sorted(a), sorted(b))
			}
			versions++
		}
	}
	t.Logf("compared %d versions on %d lines", versions, len(heads))
	// content of every file at main head, through the restored read path
	head := dst.walk("main")
	var paths []string
	for p := range head {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	specs := make([]core.FileReadSpec, len(paths))
	for i, p := range paths {
		specs[i] = core.FileReadSpec{Path: p}
	}
	res, err := dst.svc.ReadFiles(dst.ctx, dst.root, core.ReadFilesRequest{Version: "main", Files: specs})
	dst.must(err)
	for _, f := range res.Files {
		if !f.Exists || core.Hash(sha256.Sum256(f.Content)) != f.Blob || f.Blob != head[f.Path].blob {
			t.Fatalf("restored %s: content does not match its hash", f.Path)
		}
	}
	rep, err := dst.svc.VerifyAudit(dst.ctx, dst.root, core.VerifyOptions{})
	dst.must(err)
	srep, err := src.svc.VerifyAudit(src.ctx, src.root, core.VerifyOptions{})
	src.must(err)
	if !rep.OK || rep.AuditChecked != srep.AuditChecked || len(rep.Lines) != len(srep.Lines) {
		t.Fatalf("verify on restored: %+v (source %+v)", rep, srep)
	}
	for _, sec := range []string{s.a, s.b} {
		dst.auth(sec)
	}
	if _, err := dst.svc.Authenticate(dst.ctx, s.revoked); err == nil {
		t.Fatal("revoked key works after restore")
	}
}

func sorted(m map[string]entry) []string {
	var out []string
	for p, e := range m {
		out = append(out, fmt.Sprintf("%s %x %d %d", p, e.blob[:4], e.mode, e.size))
	}
	sort.Strings(out)
	return out
}

func TestExportRestoreIncremental(t *testing.T) {
	ctx := context.Background()
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := newWorld(t, pgtest.New(t), objects)
	s := buildHistory(t, src)

	w1, err := Export(ctx, src.db.Pool, objects, "backups/hum", Watermark{})
	if err != nil {
		t.Fatal(err)
	}
	if w1.Refs[1] == 0 || w1.AuditID == 0 || w1.PathID == 0 {
		t.Fatalf("watermark %+v", w1)
	}
	dst1 := newWorld(t, pgtest.New(t), objects)
	if err := Restore(ctx, dst1.db.Pool, objects, "backups/hum"); err != nil {
		t.Fatal(err)
	}
	compare(t, src, dst1, s)
	// a second restore into a database that is not empty is refused
	if err := Restore(ctx, dst1.db.Pool, objects, "backups/hum"); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("restore into a used database: %v", err)
	}

	// more history, then an incremental export
	a := src.auth(s.a)
	src.commit(a, put("/kb/later/n.md", "n\n"), del("/kb/deep/a/d.md", "d\n"))
	src.commit(a, modify("/app/main.go", "package main\n\nfunc main() {}\n", "package main\n\nfunc main() { println() }\n"))
	src.commit(a, put("/app/state/s.json", "{}\n"), del("/kb/conc/0/f.md", "file 0\n"))
	if _, err := Export(ctx, src.db.Pool, objects, "backups/hum", Watermark{}.withAudit(1)); !errors.Is(err, ErrNotContiguous) {
		t.Fatalf("gap in the chain: %v", err)
	}
	w2, err := Export(ctx, src.db.Pool, objects, "backups/hum", w1)
	if err != nil {
		t.Fatal(err)
	}
	if w2.Refs[1] != w1.Refs[1]+3 {
		t.Fatalf("watermark %+v after %+v", w2, w1)
	}
	idx, err := ReadIndex(ctx, objects, "backups/hum")
	if err != nil {
		t.Fatal(err)
	}
	if len(idx.Exports) != 2 || !idx.Exports[0].Full || idx.Exports[1].Full {
		t.Fatalf("index %+v", idx)
	}
	var m Manifest
	if err := getJSON(ctx, objects, manifestKey("backups/hum", idx.Exports[1].ID), &m); err != nil {
		t.Fatal(err)
	}
	if tf, _ := findTable(m, "changesets"); tf.Rows != 3 {
		t.Fatalf("incremental changesets: %+v", tf)
	}
	dst2 := newWorld(t, pgtest.New(t), objects)
	if err := Restore(ctx, dst2.db.Pool, objects, "backups/hum"); err != nil {
		t.Fatal(err)
	}
	compare(t, src, dst2, s)

	// the restored database takes new writes: new paths, new events
	b := dst2.auth(s.b)
	seq := dst2.commit(b, put("/kb/after/restore.md", "ok\n"))
	if seq != w2.Refs[1]+1 {
		t.Fatalf("first merge after restore got main@%d", seq)
	}
	var maxEvent int64
	if err := dst2.db.Pool.QueryRow(ctx, `SELECT min(event_id) FROM outbox`).Scan(&maxEvent); err != nil {
		t.Fatal(err)
	}
	if maxEvent <= w2.OutboxID {
		t.Fatalf("event id %d reused (source reached %d)", maxEvent, w2.OutboxID)
	}
}

func (w Watermark) withAudit(id int64) Watermark { w.AuditID = id; return w }

// A tampered table file is rejected and leaves the target untouched.
func TestRestoreRejectsTamperedFile(t *testing.T) {
	ctx := context.Background()
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := newWorld(t, pgtest.New(t), objects)
	issued, err := src.svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	src.must(err)
	src.root = src.auth(issued.Secret)
	_, err = src.svc.CreateRepo(ctx, src.root, core.CreateRepoRequest{Name: "kb"})
	src.must(err)
	src.commit(src.root, put("/kb/a.md", "a\n"))
	if _, err := Export(ctx, src.db.Pool, objects, "bk", Watermark{}); err != nil {
		t.Fatal(err)
	}
	idx, _ := ReadIndex(ctx, objects, "bk")
	key := tableKey("bk", idx.Exports[0].ID, "changesets")
	rc, err := objects.Get(ctx, key)
	src.must(err)
	var buf strings.Builder
	_, _ = fmt.Fprint(&buf, mustRead(t, rc))
	bad := strings.Replace(buf.String(), `"author_name":"Root"`, `"author_name":"Mallory"`, 1)
	if bad == buf.String() {
		t.Fatal("test did not change the file")
	}
	src.must(objects.Put(ctx, key, int64(len(bad)), strings.NewReader(bad)))
	dst := newWorld(t, pgtest.New(t), objects)
	err = Restore(ctx, dst.db.Pool, objects, "bk")
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("tampered file: %v", err)
	}
	var n int64
	if err := dst.db.Pool.QueryRow(ctx, `SELECT count(*) FROM changesets`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("failed restore left %d changesets (%v)", n, err)
	}
}

func mustRead(t *testing.T, rc interface {
	Read([]byte) (int, error)
	Close() error
}) string {
	t.Helper()
	defer rc.Close()
	var sb strings.Builder
	buf := make([]byte, 32<<10)
	for {
		n, err := rc.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return sb.String()
}

// Every table the migrations create is either exported or deliberately
// skipped, so a new migration cannot silently fall out of the backup.
func TestTablesCoverSchema(t *testing.T) {
	db := pgtest.New(t)
	rows, err := db.Pool.Query(context.Background(), `SELECT tablename FROM pg_tables WHERE schemaname = current_schema() AND tablename <> 'goose_db_version'`)
	if err != nil {
		t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, tb := range tables {
		known[tb.name] = true
	}
	for n := range skipped {
		known[n] = true
	}
	for _, n := range names {
		if !known[n] {
			t.Errorf("table %s is neither exported nor listed in skipped", n)
		}
		delete(known, n)
	}
	for n := range known {
		t.Errorf("table %s is listed but does not exist", n)
	}
}

// Rebuild on a live database reproduces the interval tables the merge path
// wrote (the 16.3 "recompute the interval tables" step on its own).
func TestRebuildInPlace(t *testing.T) {
	ctx := context.Background()
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := newWorld(t, pgtest.New(t), objects)
	buildHistory(t, w)
	before := map[string]string{}
	for _, tb := range []string{"path_versions", "dir_versions"} {
		before[tb] = tableDump(t, w.db.Pool, tb)
	}
	err = pgx.BeginFunc(ctx, w.db.Pool, func(tx pgx.Tx) error { return Rebuild(ctx, tx) })
	if err != nil {
		t.Fatal(err)
	}
	for tb, want := range before {
		if got := tableDump(t, w.db.Pool, tb); got != want {
			t.Errorf("%s: before %s, rebuilt %s", tb, want, got)
		}
	}
}
