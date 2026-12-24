package pgcore

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// queryFaults is a pgx tracer that fails the next query whose SQL contains
// an armed substring, by handing it a cancelled context. It only fires on a
// connection that has run that SQL before: pgx has the statement prepared
// there, so the error does not come back from Query but from rows.Err() once
// iteration stops, the path issue #75 is about. (On a first run the prepare
// fails and Query returns the error itself.) Unarmed it does nothing.
type queryFaults struct {
	mu    sync.Mutex
	seen  map[*pgx.Conn]map[string]bool
	match string
	fired bool
}

func (f *queryFaults) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen == nil {
		f.seen = map[*pgx.Conn]map[string]bool{}
	}
	if f.seen[conn] == nil {
		f.seen[conn] = map[string]bool{}
	}
	cached := f.seen[conn][data.SQL]
	f.seen[conn][data.SQL] = true
	if f.match == "" || f.fired || !cached || !strings.Contains(data.SQL, f.match) {
		return ctx
	}
	f.fired = true
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	return cctx
}

func (f *queryFaults) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TraceBatchStart does the same to a query sent in a batch: the first that
// matches is replaced by one the server fails, the others stay as they are.
func (f *queryFaults) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.match == "" || f.fired {
		return ctx
	}
	for _, q := range data.Batch.QueuedQueries {
		if strings.Contains(q.SQL, f.match) {
			f.fired = true
			q.SQL, q.Arguments = "SELECT (1 / (random() * 0)::int)::text", nil
			break
		}
	}
	return ctx
}

func (f *queryFaults) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (f *queryFaults) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// withFault runs call with the tracer armed for match until the fault fires
// (the pool may hand out a connection that has not run the query yet) and
// returns that call's error.
func (e *env) withFault(match string, call func() error) error {
	e.t.Helper()
	f := e.faults
	set := func(m string) {
		f.mu.Lock()
		f.match, f.fired = m, false
		f.mu.Unlock()
	}
	defer set("")
	for i := 0; i < 20; i++ {
		set(match)
		err := call()
		f.mu.Lock()
		fired := f.fired
		f.mu.Unlock()
		if fired {
			return err
		}
	}
	e.t.Fatalf("no prepared query containing %q ran", match)
	return nil
}

// The folded-name check in checkNames must not read a failed query as "no
// other name": the write has to fail instead of going through unchecked.
func TestCheckNamesQueryErrorFailsTheWrite(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/Readme.md", "r\n"))
	d := e.open(a, "names")
	write := func() error {
		_, err := e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put("/kb/README.md", "x")}})
		return err
	}
	wantCode(t, write(), apierr.CaseCollision)
	wantCode(t, e.withFault("pv.name_fold = $3 AND pv.path_id <> $4", write), apierr.Internal)
	wantCode(t, write(), apierr.CaseCollision)
}

// VerifyAudit must not report OK when listing the refs to verify failed.
func TestVerifyAuditRefsQueryErrorIsNotOK(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/a.md", "a\n"))
	verify := func() error {
		rep, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
		if err == nil && (!rep.OK || len(rep.Lines) == 0) {
			t.Fatalf("verify: %+v", rep)
		}
		return err
	}
	must(t, verify())
	err := e.withFault("FROM refs ORDER BY ref_id", func() error {
		_, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
		return err
	})
	wantCode(t, err, apierr.Internal)
	must(t, verify())
}

// A failed git_map lookup is a server error, not "commit not known".
func TestResolveGitSHAQueryErrorIsNotNotFound(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	resolve := func() error {
		_, err := e.svc.ResolveVersion(e.ctx, a, "git:abcdef1")
		return err
	}
	wantCode(t, resolve(), apierr.NotFound)
	wantCode(t, e.withFault("FROM git_map WHERE git_sha >=", resolve), apierr.Internal)
	wantCode(t, resolve(), apierr.NotFound)
}
