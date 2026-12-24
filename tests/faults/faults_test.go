// Package faults is the fault-injection layer of design 17.1 ⑦ for the
// write path: make one PostgreSQL statement or one object store call fail
// and check that hum neither half-writes nor loses anything, and that the
// client's retry takes effect exactly once.
//
// PostgreSQL faults come from a pgx tracer that hands back a cancelled
// context for the n-th statement after it is armed, so the statement fails
// before it reaches the server. Sweeping n over every statement of a merge
// hits each step of the transaction once, COMMIT included. Not covered here:
// a COMMIT that the server applied while the client saw an error (needs a
// fault after the statement ran); a killed process (17.1 ⑦'s "kill mid
// merge", see internal/testserver's crash-window test).
//
// Needs HUM_TEST_PG_DSN like the other PostgreSQL tests; skipped without it.
package faults

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

// maxSweep bounds the sweep; a merge took 29 statements when this was
// written (tests/iobudget), so 60 leaves room and still ends the loop if the
// injection somehow never fires.
const maxSweep = 60

// TestMergeIsAtomicUnderStatementFaults fails the n-th statement of a merge
// for n = 1, 2, ... until a merge runs past the fault point, and checks after
// each failure that the merge either fully happened or not at all, then that
// retrying finishes it exactly once.
func TestMergeIsAtomicUnderStatementFaults(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.agent()
	e.mustMerge(a, add("/kb/seed.md", "seed\n"))

	fired, inTx, clean := 0, 0, false
	var sawBegin, sawCommit bool
	for n := 1; n <= maxSweep; n++ {
		path, content := fmt.Sprintf("/kb/f/%02d.md", n), fmt.Sprintf("probe %d\n", n)
		d, w := e.draft(a, add(path, content))
		head0 := e.head(a)

		e.pg.arm(n)
		_, err := e.svc.Merge(ctx, a, core.MergeRequest{DraftID: d, Rev: w})
		sh := e.pg.disarm()
		if !sh.hit {
			// The merge needs fewer than n statements: it ran clean.
			if err != nil {
				t.Fatalf("n=%d: merge without a fault failed: %v", n, err)
			}
			e.checkMerged(a, d, path, content, head0+1)
			clean = true
			break
		}
		fired++
		if sh.inTx {
			inTx++
		}
		sawBegin = sawBegin || isBegin(sh.sql)
		sawCommit = sawCommit || strings.EqualFold(sh.sql, "commit")
		if err == nil {
			// The failure was swallowed. Report it and keep sweeping: the
			// merge still has to be complete, and later points still count.
			t.Errorf("n=%d: statement %d failed but Merge reported success (an ignored error? best-effort statements belong in bestEffort)\nfailed: %s\nall statements while armed:\n  %s",
				n, n, sh.sql, strings.Join(sh.trail, "\n  "))
			e.checkMerged(a, d, path, content, head0+1)
			continue
		}

		// Atomic: all or nothing.
		head1 := e.head(a)
		dr, gerr := e.svc.GetDraft(ctx, a, d)
		if gerr != nil {
			t.Fatalf("n=%d: get draft: %v", n, gerr)
		}
		f := e.read(a, "main", path)
		switch {
		case head1 == head0:
			if f.Exists || dr.State != core.DraftOpen {
				t.Fatalf("n=%d: main unchanged but file exists=%v, draft state %v", n, f.Exists, dr.State)
			}
		case head1 == head0+1:
			if !f.Exists || string(f.Content) != content || dr.State != core.DraftMerged || dr.MergedSeq != head1 {
				t.Fatalf("n=%d: main moved to %d but file %+v, draft %+v", n, head1, f, dr)
			}
		default:
			t.Fatalf("n=%d: main went from %d to %d on one failed merge", n, head0, head1)
		}

		// The retry finishes it exactly once.
		_, err = e.svc.Merge(ctx, a, core.MergeRequest{DraftID: d, Rev: w})
		if head1 == head0 && err != nil {
			t.Fatalf("n=%d: retry after a failed merge: %v", n, err)
		}
		if head1 == head0+1 && codeOf(err) != apierr.DraftClosed {
			t.Fatalf("n=%d: retry of a merge that landed: %v, want %s", n, err, apierr.DraftClosed)
		}
		e.checkMerged(a, d, path, content, head0+1)
	}
	if !clean {
		t.Fatalf("the merge never ran past the fault point within %d statements; raise maxSweep", maxSweep)
	}
	// The reads before the transaction make the all-or-nothing check easy;
	// the sweep must also have failed BEGIN, COMMIT and the writes between.
	if !sawBegin || !sawCommit || inTx < 8 {
		t.Fatalf("faults fired at %d positions, %d inside the transaction (begin %v, commit %v); the sweep did not cover the merge transaction",
			fired, inTx, sawBegin, sawCommit)
	}
	e.checkAudit()
	t.Logf("faults injected at %d statement positions of a merge, %d inside its transaction", fired, inTx)
}

// TestWriteIsAtomicUnderObjectStoreFaults fails the object store on a write
// and on a read: the write leaves the draft as it was, the read reports an
// error instead of wrong content, and both work again once the store does.
func TestWriteIsAtomicUnderObjectStoreFaults(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.agent()
	d, err := e.svc.OpenDraft(ctx, a, core.OpenDraftRequest{Title: "obj faults"})
	if err != nil {
		t.Fatal(err)
	}

	e.obj.failPut.Store(true)
	_, err = e.svc.WriteChanges(ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{add("/kb/x.md", "x\n")}})
	e.obj.failPut.Store(false)
	if err == nil {
		t.Fatal("write succeeded while the object store refused every put")
	}
	dr, err := e.svc.GetDraft(ctx, a, d.Draft.ID)
	if err != nil || dr.Rev != 0 || dr.State != core.DraftOpen {
		t.Fatalf("draft after a failed write: %+v %v", dr, err)
	}
	if f := e.read(a, "draft/"+d.Draft.ID, "/kb/x.md"); f.Exists {
		t.Fatal("failed write left the file in the draft")
	}

	w, err := e.svc.WriteChanges(ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{add("/kb/x.md", "x\n")}})
	if err != nil || w.Rev != 1 {
		t.Fatalf("write after the store recovered: %+v %v", w, err)
	}
	m, err := e.svc.Merge(ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	if err != nil {
		t.Fatal(err)
	}

	e.obj.failGet.Store(true)
	r, err := e.svc.ReadFiles(ctx, a, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: "/kb/x.md"}}})
	e.obj.failGet.Store(false)
	if err == nil || codeOf(err) != apierr.Unavailable || e.obj.gets.Load() == 0 {
		t.Fatalf("read under a failing store: err %v (want %s after reading the store, %d store reads), files %+v",
			err, apierr.Unavailable, e.obj.gets.Load(), r.Files)
	}
	if f := e.read(a, "main@"+strconv.FormatInt(m.Seq, 10), "/kb/x.md"); !f.Exists || string(f.Content) != "x\n" {
		t.Fatalf("read after the store recovered: %+v", f)
	}
	e.checkAudit()
}

// --- environment -----------------------------------------------------------

type env struct {
	t     *testing.T
	svc   *pgcore.Service
	admin core.Caller
	pg    *faultTracer
	obj   *faultStore
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	db := pgtest.New(t)
	cfg, err := pgxpool.ParseConfig(db.DSN)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = db.Schema
	cfg.MaxConns = 4
	ft := &faultTracer{}
	cfg.ConnConfig.Tracer = ft
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fs, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj := &faultStore{inner: fs}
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
	if _, err := svc.CreateRepo(ctx, admin, core.CreateRepoRequest{Name: "kb"}); err != nil {
		t.Fatal(err)
	}
	return &env{t: t, svc: svc, admin: admin, pg: ft, obj: obj}
}

func (e *env) agent() core.Caller {
	e.t.Helper()
	ctx := context.Background()
	k, err := e.svc.IssueKey(ctx, e.admin, core.IssueKeyRequest{Name: "agent", Kind: core.KeyService, Paths: []string{"/kb/"},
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

// draft opens a draft and writes the changes; it returns the id and rev.
func (e *env) draft(c core.Caller, ch ...core.Change) (string, int) {
	e.t.Helper()
	ctx := context.Background()
	d, err := e.svc.OpenDraft(ctx, c, core.OpenDraftRequest{Title: "probe"})
	if err != nil {
		e.t.Fatal(err)
	}
	w, err := e.svc.WriteChanges(ctx, c, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: ch})
	if err != nil {
		e.t.Fatal(err)
	}
	return d.Draft.ID, w.Rev
}

func (e *env) mustMerge(c core.Caller, ch ...core.Change) {
	e.t.Helper()
	d, w := e.draft(c, ch...)
	if _, err := e.svc.Merge(context.Background(), c, core.MergeRequest{DraftID: d, Rev: w}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) read(c core.Caller, version, path string) core.FileResult {
	e.t.Helper()
	r, err := e.svc.ReadFiles(context.Background(), c, core.ReadFilesRequest{Version: version, Files: []core.FileReadSpec{{Path: path}}})
	if err != nil || len(r.Files) != 1 {
		e.t.Fatalf("read %s at %s: %v", path, version, err)
	}
	return r.Files[0]
}

func (e *env) head(c core.Caller) int64 {
	e.t.Helper()
	r, err := e.svc.ReadFiles(context.Background(), c, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: "/kb/seed.md"}}})
	if err != nil {
		e.t.Fatal(err)
	}
	return r.Version.Seq
}

// checkMerged: the draft is merged at seq, main's head is seq, the file is there.
func (e *env) checkMerged(c core.Caller, draftID, path, content string, seq int64) {
	e.t.Helper()
	dr, err := e.svc.GetDraft(context.Background(), c, draftID)
	if err != nil || dr.State != core.DraftMerged || dr.MergedSeq != seq {
		e.t.Fatalf("draft %s: %+v %v, want merged at %d", draftID, dr, err, seq)
	}
	if h := e.head(c); h != seq {
		e.t.Fatalf("main head %d, want %d", h, seq)
	}
	if f := e.read(c, "main", path); !f.Exists || string(f.Content) != content {
		e.t.Fatalf("%s at head: %+v", path, f)
	}
}

func (e *env) checkAudit() {
	e.t.Helper()
	rep, err := e.svc.VerifyAudit(context.Background(), e.admin, core.VerifyOptions{})
	if err != nil || !rep.OK {
		e.t.Fatalf("audit verify: %v %+v", err, rep.FirstFailure)
	}
}

func codeOf(err error) apierr.Code {
	var ce *core.Error
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}

// --- fault injection -------------------------------------------------------

// faultTracer fails the n-th statement after arm(n) by handing pgx an
// already-cancelled context for it.
type faultTracer struct {
	mu     sync.Mutex
	armed  bool
	target int
	seen   int
	fired  bool
	sql    string   // the statement that was failed
	trail  []string // statements seen while armed, for diagnosis
	inTx   bool     // between begin and commit/rollback when the fault fired
	open   bool     // a transaction is open (tracks begin/commit/rollback)
}

// shot is what one armed run saw.
type shot struct {
	hit   bool
	sql   string
	inTx  bool
	trail []string
}

// bestEffort lists statements whose errors pgcore ignores on purpose (a
// cache fill); failing them says nothing about atomicity.
func bestEffort(sql string) bool {
	return strings.HasPrefix(sql, "UPDATE blobs SET line_count")
}

func (f *faultTracer) arm(n int) {
	f.mu.Lock()
	f.armed, f.target, f.seen, f.fired, f.sql, f.trail, f.inTx, f.open = true, n, 0, false, "", nil, false, false
	f.mu.Unlock()
}

// disarm stops injecting and returns what the run saw.
func (f *faultTracer) disarm() shot {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed = false
	return shot{hit: f.fired, sql: f.sql, inTx: f.inTx, trail: append([]string(nil), f.trail...)}
}

func (f *faultTracer) next(ctx context.Context, sql string) context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.armed {
		return ctx
	}
	line := oneLine(sql)
	f.trail = append(f.trail, line)
	lower := strings.ToLower(line)
	wasOpen := f.open
	switch {
	case lower == "begin" || strings.HasPrefix(lower, "begin "):
		f.open = true
	case lower == "commit" || lower == "rollback":
		f.open = false
	}
	if f.fired || bestEffort(line) {
		return ctx
	}
	f.seen++
	if f.seen != f.target {
		return ctx
	}
	f.fired = true
	f.sql = line
	f.inTx = wasOpen || f.open
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	return cctx
}

func (f *faultTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return f.next(ctx, d.SQL)
}

func oneLine(sql string) string {
	s := strings.Join(strings.Fields(sql), " ")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}
func (f *faultTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

var _ pgx.QueryTracer = (*faultTracer)(nil)

// faultStore wraps an object store; failPut / failGet make those calls error
// like an unavailable S3 would.
type faultStore struct {
	inner   core.ObjectStore
	failPut atomic.Bool
	failGet atomic.Bool
	gets    atomic.Int64 // reads attempted while failGet was set
}

var errUnavailable = errors.New("faults: object store unavailable (injected 503)")

func (s *faultStore) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	if s.failPut.Load() {
		return errUnavailable
	}
	return s.inner.Put(ctx, key, size, body)
}
func (s *faultStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if s.failGet.Load() {
		s.gets.Add(1)
		return nil, errUnavailable
	}
	return s.inner.Get(ctx, key)
}
func (s *faultStore) GetRange(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	if s.failGet.Load() {
		s.gets.Add(1)
		return nil, errUnavailable
	}
	return s.inner.GetRange(ctx, key, off, n)
}
func (s *faultStore) Copy(ctx context.Context, src, dst string) error {
	if s.failPut.Load() {
		return errUnavailable
	}
	return s.inner.Copy(ctx, src, dst)
}
func (s *faultStore) Delete(ctx context.Context, key string) error { return s.inner.Delete(ctx, key) }
func (s *faultStore) Exists(ctx context.Context, key string) (bool, error) {
	return s.inner.Exists(ctx, key)
}
func (s *faultStore) SignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return s.inner.SignGet(ctx, key, ttl)
}

var _ core.ObjectStore = (*faultStore)(nil)

// isBegin says whether sql opens a transaction: "begin", or "begin
// isolation level read committed" as pgcore's inTx (pgx.TxOptions) sends it.
func isBegin(sql string) bool {
	f := strings.Fields(strings.ToLower(sql))
	return len(f) > 0 && f[0] == "begin"
}
