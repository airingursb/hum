// Package iobudget is the access-count gate of design 17.1 ⑨: one merge, one
// read by path and one directory listing must not touch PostgreSQL or the
// object store more often when the repo grows. Each test builds the same
// probe files in a small repo and in a large one (many more files, many more
// versions), runs the same operation in both, and compares the counts.
//
// Needs HUM_TEST_PG_DSN like the other PostgreSQL tests; skipped without it.
package iobudget

import (
	"context"
	"fmt"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// Repo shapes. The large one has 100x the files under /kb/big/ and 10x the
// history; the probe files under /kb/docs/ are the same in both.
type shape struct {
	name      string
	bigDirs   int // directories under /kb/big/, one file each
	historyCh int // extra changesets that rewrite /kb/noise.md
}

var (
	small = shape{name: "small", bigDirs: 20, historyCh: 3}
	large = shape{name: "large", bigDirs: 2000, historyCh: 30}
)

// Upper bounds per operation, so a regression that stays constant but jumps
// (say, one query per directory level turning into ten) is still caught.
// Measured on the first CI run (pg / obj, same in both shapes): open 16/0,
// write 32/1, merge 29/0, read 4/1, listDocs 3/0, listBig 3/0. The bounds
// leave about 20% room; raise them on purpose, in the same PR as the change
// that needs it. merge 35 -> 36: the retention reuse check (R4,
// reviveBlobs) reads the blobs rows a merge reuses once, in its
// transaction (write went 36 -> 37, still inside its bound). merge 36 ->
// 38: the purge check (13.9) takes the shared purge lock before the line
// gets new content (writeLineFiles) and before the reuse check
// (reviveBlobs), one statement each; the check itself rides on the blobs
// reads both already make (write went 37 -> 38, at its bound).
var limits = map[string]counts{
	"open":     {PG: 20, Obj: 0},
	"write":    {PG: 38, Obj: 1},
	"merge":    {PG: 38, Obj: 0},
	"read":     {PG: 5, Obj: 1},
	"listDocs": {PG: 4, Obj: 0},
	"listBig":  {PG: 4, Obj: 0},
}

type counts struct{ PG, Obj int64 }

func (c counts) String() string { return fmt.Sprintf("pg=%d obj=%d", c.PG, c.Obj) }

func TestAccessCountsDoNotGrowWithRepo(t *testing.T) {
	got := map[string]map[string]counts{}
	for _, sh := range []shape{small, large} {
		got[sh.name] = measure(t, sh)
	}
	ops := make([]string, 0, len(limits))
	for op := range limits {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	for _, op := range ops {
		s, l, lim := got[small.name][op], got[large.name][op], limits[op]
		t.Logf("%-8s small %-14s large %s", op, s, l)
		if l.PG > s.PG || l.Obj > s.Obj {
			t.Errorf("%s: access count grows with the repo: small %s, large %s", op, s, l)
		}
		if l.PG > lim.PG || l.Obj > lim.Obj {
			t.Errorf("%s: %s is over the limit %s", op, l, lim)
		}
	}
}

// measure builds a repo of the given shape, then runs and counts each probed
// operation once.
func measure(t *testing.T, sh shape) map[string]counts {
	t.Helper()
	ctx := context.Background()
	e := newEnv(t)
	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: "kb"}); err != nil {
		t.Fatal(err)
	}
	a := e.agent("/kb/")

	// Probe files, identical in both shapes.
	e.commit(a, add("/kb/docs/a.md", "alpha\n"), add("/kb/docs/b.md", "beta\n"), add("/kb/noise.md", "0\n"))
	// Bulk: many flat directories, written in batches.
	const batch = 250
	for i := 0; i < sh.bigDirs; i += batch {
		var ch []core.Change
		for j := i; j < i+batch && j < sh.bigDirs; j++ {
			ch = append(ch, add(fmt.Sprintf("/kb/big/d%05d/f.md", j), fmt.Sprintf("file %d\n", j)))
		}
		e.commit(a, ch...)
	}
	// History: more versions of the repo, none touching the probe files.
	for i := 1; i <= sh.historyCh; i++ {
		f := e.readFile(a, "main", "/kb/noise.md")
		e.commit(a, core.Change{Path: "/kb/noise.md", Op: core.OpModify, BaseBlob: &f.Blob, Content: []byte(fmt.Sprintf("%d\n", i))})
	}

	out := map[string]counts{}
	var d core.OpenDraftResult
	out["open"] = e.count(func() error {
		var err error
		d, err = e.svc.OpenDraft(ctx, a, core.OpenDraftRequest{Title: "probe", Paths: []string{"/kb/docs/"}})
		return err
	})
	base := e.readFile(a, "main", "/kb/docs/a.md")
	var w core.WriteChangesResult
	out["write"] = e.count(func() error {
		var err error
		w, err = e.svc.WriteChanges(ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 0,
			Changes: []core.Change{{Path: "/kb/docs/a.md", Op: core.OpModify, BaseBlob: &base.Blob, Content: []byte("alpha\nmore\n")}}})
		return err
	})
	out["merge"] = e.count(func() error {
		m, err := e.svc.Merge(ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
		if err == nil && m.Unchanged {
			err = fmt.Errorf("probe merge came back unchanged")
		}
		return err
	})
	out["read"] = e.count(func() error {
		r, err := e.svc.ReadFiles(ctx, a, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: "/kb/docs/b.md"}}})
		if err == nil && (len(r.Files) != 1 || string(r.Files[0].Content) != "beta\n") {
			err = fmt.Errorf("read %+v", r.Files)
		}
		return err
	})
	out["listDocs"] = e.count(func() error {
		_, err := e.svc.ListTree(ctx, a, core.ListTreeRequest{Version: "main", Path: "/kb/docs/"})
		return err
	})
	out["listBig"] = e.count(func() error {
		// One fixed-size page of the directory that grows: the page must cost
		// the same whether the directory has 20 entries or 2000.
		_, err := e.svc.ListTree(ctx, a, core.ListTreeRequest{Version: "main", Path: "/kb/big/", Page: core.Page{Limit: 10}})
		return err
	})
	return out
}

type env struct {
	t     *testing.T
	svc   *pgcore.Service
	admin core.Caller
	pg    *queryCounter
	obj   *countingStore
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	db := pgtest.New(t) // migrated schema of its own; skips without HUM_TEST_PG_DSN

	// A second pool on the same schema with a tracer that counts statements.
	cfg, err := pgxpool.ParseConfig(db.DSN)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = db.Schema
	cfg.MaxConns = 8
	qc := &queryCounter{}
	cfg.ConnConfig.Tracer = qc
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	fs, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj := &countingStore{inner: fs}
	svc, err := pgcore.New(pgcore.Config{Pool: pool, Objects: obj, Merger: merge.Merger{}})
	if err != nil {
		t.Fatal(err)
	}
	issued, err := svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	admin, err := svc.Authenticate(ctx, issued.Secret)
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, svc: svc, admin: admin, pg: qc, obj: obj}
}

func (e *env) agent(paths ...string) core.Caller {
	e.t.Helper()
	ctx := context.Background()
	k, err := e.svc.IssueKey(ctx, e.admin, core.IssueKeyRequest{Name: "agent", Kind: core.KeyService, Paths: paths,
		Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	if err != nil {
		e.t.Fatal(err)
	}
	c, err := e.svc.Authenticate(ctx, k.Secret)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func add(path, content string) core.Change {
	return core.Change{Path: path, Op: core.OpAdd, Content: []byte(content)}
}

// commit opens a draft over the changed paths, writes and merges it.
func (e *env) commit(c core.Caller, ch ...core.Change) {
	e.t.Helper()
	ctx := context.Background()
	d, err := e.svc.OpenDraft(ctx, c, core.OpenDraftRequest{Title: "setup"})
	if err != nil {
		e.t.Fatalf("open: %v", err)
	}
	w, err := e.svc.WriteChanges(ctx, c, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 0, Changes: ch})
	if err != nil {
		e.t.Fatalf("write: %v", err)
	}
	if _, err := e.svc.Merge(ctx, c, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev}); err != nil {
		e.t.Fatalf("merge: %v", err)
	}
}

func (e *env) readFile(c core.Caller, version, path string) core.FileResult {
	e.t.Helper()
	r, err := e.svc.ReadFiles(context.Background(), c, core.ReadFilesRequest{Version: version, Files: []core.FileReadSpec{{Path: path}}})
	if err != nil || len(r.Files) != 1 || !r.Files[0].Exists {
		e.t.Fatalf("read %s: %v %+v", path, err, r.Files)
	}
	return r.Files[0]
}

// count runs fn with the counters reset and returns what it used.
func (e *env) count(fn func() error) counts {
	e.t.Helper()
	e.pg.n.Store(0)
	e.obj.n.Store(0)
	e.pg.on.Store(true)
	e.obj.on.Store(true)
	err := fn()
	e.pg.on.Store(false)
	e.obj.on.Store(false)
	if err != nil {
		e.t.Fatal(err)
	}
	return counts{PG: e.pg.n.Load(), Obj: e.obj.n.Load()}
}

// queryCounter counts every statement sent to PostgreSQL, including BEGIN and
// COMMIT, each statement of a batch, and COPY.
type queryCounter struct {
	on atomic.Bool
	n  atomic.Int64
}

func (q *queryCounter) hit() {
	if q.on.Load() {
		q.n.Add(1)
	}
}

func (q *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	q.hit()
	return ctx
}
func (q *queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (q *queryCounter) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}
func (q *queryCounter) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) { q.hit() }
func (q *queryCounter) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}
func (q *queryCounter) TraceCopyFromStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceCopyFromStartData) context.Context {
	q.hit()
	return ctx
}
func (q *queryCounter) TraceCopyFromEnd(context.Context, *pgx.Conn, pgx.TraceCopyFromEndData) {}

var (
	_ pgx.QueryTracer    = (*queryCounter)(nil)
	_ pgx.BatchTracer    = (*queryCounter)(nil)
	_ pgx.CopyFromTracer = (*queryCounter)(nil)
)

// countingStore counts every call into the object store.
type countingStore struct {
	inner core.ObjectStore
	on    atomic.Bool
	n     atomic.Int64
	mu    sync.Mutex
	calls []string // for the failure message
}

func (s *countingStore) hit(op, key string) {
	if !s.on.Load() {
		return
	}
	s.n.Add(1)
	s.mu.Lock()
	s.calls = append(s.calls, op+" "+key)
	s.mu.Unlock()
}

func (s *countingStore) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	s.hit("put", key)
	return s.inner.Put(ctx, key, size, body)
}
func (s *countingStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	s.hit("get", key)
	return s.inner.Get(ctx, key)
}
func (s *countingStore) GetRange(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	s.hit("getrange", key)
	return s.inner.GetRange(ctx, key, off, n)
}
func (s *countingStore) Copy(ctx context.Context, src, dst string) error {
	s.hit("copy", src)
	return s.inner.Copy(ctx, src, dst)
}
func (s *countingStore) Delete(ctx context.Context, key string) error {
	s.hit("delete", key)
	return s.inner.Delete(ctx, key)
}
func (s *countingStore) Exists(ctx context.Context, key string) (bool, error) {
	s.hit("exists", key)
	return s.inner.Exists(ctx, key)
}
func (s *countingStore) SignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	s.hit("sign", key)
	return s.inner.SignGet(ctx, key, ttl)
}

var _ core.ObjectStore = (*countingStore)(nil)
