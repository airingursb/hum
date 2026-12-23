package pgcore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// The write-time reuse check (R4, reviveBlobs in reuse.go) against the
// reclaim job (R5, ReclaimBlobs). Tests that need the job's timing run the
// real job with retentionHook; the others set the retention columns with
// SQL as the job leaves them (mark).

type reclaimState int

const (
	stateDue       reclaimState = iota + 1 // reclaim_after passed, object stored
	stateHalfDone                          // reclaim_after passed, object gone: a reclaim deleted it and did not commit
	stateReclaimed                         // reclaimed_at set, object gone
)

// mark sets the retention columns of content's blobs row at blobLevel as
// the job leaves them, deleting the object where the job would have.
func (e *env) mark(content []byte, st reclaimState) {
	e.t.Helper()
	hh := h(string(content))
	set := `reclaim_after = now() - interval '1 minute'`
	if st == stateReclaimed {
		set = `reclaimed_at = now() - interval '1 minute', reclaim_after = NULL`
	}
	tag, err := e.pool.Exec(e.ctx, `UPDATE blobs SET `+set+` WHERE sha256 = $1 AND level = $2`, hh[:], blobLevel)
	if err != nil || tag.RowsAffected() != 1 {
		e.t.Fatalf("mark: %v (%d rows)", err, tag.RowsAffected())
	}
	if st != stateDue {
		must(e.t, e.obj.Delete(e.ctx, blobKey(hh, blobLevel, 0)))
	}
}

// wantRevived checks content is stored at blobLevel and its row is live
// and no longer marked.
func (e *env) wantRevived(content []byte) {
	e.t.Helper()
	hh := h(string(content))
	rc, err := e.obj.Get(e.ctx, blobKey(hh, blobLevel, 0))
	if err != nil {
		e.t.Fatalf("object of %.30q: %v", content, err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, content) {
		e.t.Fatalf("object of %.30q holds %.30q", content, got)
	}
	var marked bool
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT reclaim_after IS NOT NULL OR reclaimed_at IS NOT NULL FROM blobs WHERE sha256 = $1 AND level = $2`,
		hh[:], blobLevel).Scan(&marked))
	if marked {
		e.t.Fatalf("row of %.30q still marked: %+v", content, e.blobRows(string(content)))
	}
}

func pathFor(b []byte) string { return fmt.Sprintf("/kb/r/%x.txt", h(string(b))) }

// conflicted makes a conflict on p in a new draft of c (both sides changed
// it) and returns the draft.
func (e *env) conflicted(c core.Caller, p string) string {
	e.t.Helper()
	e.commit(c, put(p, "base\n"))
	d := e.open(c, "conflicted")
	w := e.write(c, d.Draft.ID, 0, modify(p, h("base\n"), "mine\n"))
	e.commit(c, modify(p, h("base\n"), "theirs\n"))
	_, err := e.svc.Merge(e.ctx, c, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	wantCode(e.t, err, apierr.MergeConflict)
	return d.Draft.ID
}

// writer is one way a write reuses content it holds. prep runs before the
// content is marked and returns the draft; do is the write.
type writer struct {
	name string
	prep func(e *env, c core.Caller, b []byte) string
	do   func(e *env, c core.Caller, draft string, b []byte) error
}

func upload(e *env, c core.Caller, draft string, b []byte) {
	e.t.Helper()
	if _, err := e.svc.Upload(e.ctx, c, draft, h(string(b)), int64(len(b)), bytes.NewReader(b)); err != nil {
		e.t.Fatalf("upload: %v", err)
	}
}

func resolveWith(e *env, c core.Caller, draft string, r core.Resolution) error {
	_, err := e.svc.Resolve(e.ctx, c, core.ResolveRequest{DraftID: draft, ExpectedRev: e.draft(c, draft).Rev, Resolutions: []core.Resolution{r}})
	return err
}

var writers = []writer{
	{name: "inline", prep: func(e *env, c core.Caller, b []byte) string { return e.open(c, "inline").Draft.ID },
		do: func(e *env, c core.Caller, draft string, b []byte) error {
			_, err := e.svc.WriteChanges(e.ctx, c, core.WriteChangesRequest{DraftID: draft, Changes: []core.Change{{Path: pathFor(b), Op: core.OpAdd, Content: b}}})
			return err
		}},
	{name: "new_blob", prep: func(e *env, c core.Caller, b []byte) string {
		d := e.open(c, "new_blob").Draft.ID
		upload(e, c, d, b)
		return d
	}, do: func(e *env, c core.Caller, draft string, b []byte) error {
		hh := h(string(b))
		_, err := e.svc.WriteChanges(e.ctx, c, core.WriteChangesRequest{DraftID: draft, Changes: []core.Change{{Path: pathFor(b), Op: core.OpAdd, NewBlob: &hh}}})
		return err
	}},
	{name: "resolve", prep: func(e *env, c core.Caller, b []byte) string { return e.conflicted(c, pathFor(b)) },
		do: func(e *env, c core.Caller, draft string, b []byte) error {
			return resolveWith(e, c, draft, core.Resolution{Path: pathFor(b), Take: core.TakeContent, Content: b})
		}},
	{name: "resolve_new_blob", prep: func(e *env, c core.Caller, b []byte) string {
		d := e.conflicted(c, pathFor(b))
		upload(e, c, d, b)
		return d
	}, do: func(e *env, c core.Caller, draft string, b []byte) error {
		hh := h(string(b))
		return resolveWith(e, c, draft, core.Resolution{Path: pathFor(b), Take: core.TakeContent, NewBlob: &hh})
	}},
}

// countStore counts object writes and existence checks of blobs/ keys.
type countStore struct {
	*memStore
	puts, exists atomic.Int64
}

func (s *countStore) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	if strings.HasPrefix(key, "blobs/") {
		s.puts.Add(1)
	}
	return s.memStore.Put(ctx, key, size, body)
}

func (s *countStore) Copy(ctx context.Context, src, dst string) error {
	if strings.HasPrefix(dst, "blobs/") {
		s.puts.Add(1)
	}
	return s.memStore.Copy(ctx, src, dst)
}

func (s *countStore) Exists(ctx context.Context, key string) (bool, error) {
	if strings.HasPrefix(key, "blobs/") {
		s.exists.Add(1)
	}
	return s.memStore.Exists(ctx, key)
}

// Content the job marked, half deleted or deleted is stored again by the
// write that reuses it, and the row is cleared: nothing an acknowledged
// write references lacks its object. A clean row is reused without any
// object store call.
func TestReuseRevivesMarkedContent(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	c := e.agent("/kb/")
	for _, w := range writers {
		for _, st := range []reclaimState{stateDue, stateHalfDone, stateReclaimed} {
			b := []byte(fmt.Sprintf("%s state %d\n", w.name, st))
			_, _, err := e.svc.putBlob(e.ctx, e.pool, b, blobLevel)
			must(t, err)
			d := w.prep(e, c, b)
			e.mark(b, st)
			if err := w.do(e, c, d, b); err != nil {
				t.Fatalf("%s state %d: %v", w.name, st, err)
			}
			e.wantRevived(b)
			if got := e.read(c, "draft/"+d, pathFor(b)); !bytes.Equal(got.Content, b) {
				t.Fatalf("%s state %d: read back %.30q", w.name, st, got.Content)
			}
		}
	}
	store := &countStore{memStore: e.obj}
	e.svc.objects = store
	for _, w := range writers[:1] {
		b := []byte("clean " + w.name + "\n")
		_, _, err := e.svc.putBlob(e.ctx, e.pool, b, blobLevel)
		must(t, err)
		d := w.prep(e, c, b)
		store.puts.Store(0)
		must(t, w.do(e, c, d, b))
		if n, x := store.puts.Load(), store.exists.Load(); n != 0 || x != 0 {
			t.Fatalf("%s: %d object writes, %d existence checks for clean reused content, want 0", w.name, n, x)
		}
	}
}

// The order the R5 author asked for (#145): the reclaim holds the due row
// (hook "reclaim:locked") when a write reuses its content. The write stores
// nothing outside its transaction (the row is live), then waits on the
// row's lock inside it; the reclaim finds no reference, deletes the object,
// sets reclaimed_at and commits; the write then reads the row reclaimed and
// must store the object again under its lock before it commits. Afterwards
// the content is readable: object there, row live.
func TestReuseReclaimCommitsWhileWriterWaits(t *testing.T) {
	for _, w := range []writer{writers[0], writers[2]} { // content in hand: inline, resolve
		t.Run(w.name, func(t *testing.T) {
			e := prunable(t)
			c := e.agent("/kb/")
			reused := []byte("/kb/state/a.json v1\n")
			d := w.prep(e, c, reused)
			if rep := e.prune(); rep.Rows != 6 {
				t.Fatalf("prune %+v", rep)
			}
			e.advance(7*day + time.Minute)
			waited, errc := waitsOnBlobLock(e, "reclaim:locked", func() error { return w.do(e, c, d, reused) })
			rep := e.reclaim()
			if !*waited {
				t.Fatalf("writer did not wait on its blobs FOR UPDATE (returned %v)", <-errc)
			}
			must(t, <-errc)
			if rep.Deleted != 6 {
				t.Fatalf("reclaim %+v", rep)
			}
			e.wantRevived(reused)
			if got := e.read(c, "draft/"+d, pathFor(reused)); !bytes.Equal(got.Content, reused) {
				t.Fatalf("read back %.30q", got.Content)
			}
			// The job leaves the revived row alone from now on.
			e.advance(time.Hour)
			if rep := e.reclaim(); rep.Deleted+rep.Kept+rep.Failed != 0 {
				t.Fatalf("reclaim after the write %+v", rep)
			}
			if !e.objectExists(string(reused)) {
				t.Fatal("revived object deleted")
			}
		})
	}
}

// The writer first: it holds the marked row ("reuse:locked") when the
// reclaim runs. The reclaim skips the row without waiting and deletes only
// the others; once the writer has committed, reclaim_after is clear, so
// the job keeps the content for good.
func TestReuseWriterHoldsRowReclaimSkips(t *testing.T) {
	for _, w := range writers {
		t.Run(w.name, func(t *testing.T) {
			e := prunable(t)
			c := e.agent("/kb/")
			reused := []byte("/kb/state/b.json v2\n")
			d := w.prep(e, c, reused)
			if rep := e.prune(); rep.Rows != 6 {
				t.Fatalf("prune %+v", rep)
			}
			e.advance(7*day + time.Minute)
			var rep core.ReclaimReport
			var repErr error
			var waited time.Duration
			e.svc.reuseHook = func(s string) {
				e.svc.reuseHook = nil
				ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
				defer cancel()
				start := time.Now()
				rep, repErr = e.svc.ReclaimBlobs(ctx, e.run(), 0)
				waited = time.Since(start)
			}
			must(t, w.do(e, c, d, reused))
			must(t, repErr)
			if waited > 3*time.Second {
				t.Fatalf("reclaim waited %v for the writer's row", waited)
			}
			// new_blob: the live upload is a reference, so the job would keep
			// the content anyway; it still must not touch the locked row.
			if rep.Deleted != 5 || rep.Failed != 0 || rep.Kept != 0 {
				t.Fatalf("reclaim with the writer's row locked %+v", rep)
			}
			e.wantRevived(reused)
			e.advance(time.Hour)
			if rep := e.reclaim(); rep.Deleted+rep.Kept+rep.Failed != 0 {
				t.Fatalf("reclaim after the writer committed %+v", rep)
			}
			if !e.objectExists(string(reused)) {
				t.Fatal("object of the reused content deleted")
			}
		})
	}
}

// Two writers reuse the same marked contents in opposite orders at the
// same time. The rows are locked in (sha256, level) order in one statement,
// so neither can hold one row while waiting for another the other holds
// (PostgreSQL would abort one with a deadlock error).
func TestReuseTwoWritersNoDeadlock(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	c := e.agent("/kb/")
	const n = 40
	for round := 0; round < 5; round++ {
		var contents [][]byte
		for i := 0; i < n; i++ {
			b := []byte(fmt.Sprintf("round %d content %d\n", round, i))
			_, _, err := e.svc.putBlob(e.ctx, e.pool, b, blobLevel)
			must(t, err)
			e.mark(b, stateDue)
			contents = append(contents, b)
		}
		da, db := e.open(c, "a").Draft.ID, e.open(c, "b").Draft.ID
		var cha, chb []core.Change
		for i := range contents {
			cha = append(cha, core.Change{Path: fmt.Sprintf("/kb/a%d/%d.txt", round, i), Op: core.OpAdd, Content: contents[i]})
			j := n - 1 - i
			chb = append(chb, core.Change{Path: fmt.Sprintf("/kb/b%d/%d.txt", round, j), Op: core.OpAdd, Content: contents[j]})
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for k, w := range []struct {
			d  string
			ch []core.Change
		}{{da, cha}, {db, chb}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[k] = e.svc.WriteChanges(e.ctx, c, core.WriteChangesRequest{DraftID: w.d, Changes: w.ch})
			}()
		}
		close(start)
		wg.Wait()
		for k, err := range errs {
			if err != nil {
				t.Fatalf("round %d writer %d: %v", round, k, err)
			}
		}
		for _, b := range contents {
			e.wantRevived(b)
		}
	}
	// New content uploaded to both drafts: promoteUploads inserts the rows
	// (registerBlobs), also in (sha256, level) order, so two writers
	// inserting the same new rows in opposite orders do not deadlock on the
	// unique index either.
	for round := 0; round < 5; round++ {
		da, db := e.open(c, "ua").Draft.ID, e.open(c, "ub").Draft.ID
		var cha, chb []core.Change
		var contents [][]byte
		for i := 0; i < n; i++ {
			b := []byte(fmt.Sprintf("upload round %d content %d\n", round, i))
			upload(e, c, da, b)
			upload(e, c, db, b)
			contents = append(contents, b)
		}
		for i := range contents {
			hi := h(string(contents[i]))
			cha = append(cha, core.Change{Path: fmt.Sprintf("/kb/ua%d/%d.txt", round, i), Op: core.OpAdd, NewBlob: &hi})
			j := n - 1 - i
			hj := h(string(contents[j]))
			chb = append(chb, core.Change{Path: fmt.Sprintf("/kb/ub%d/%d.txt", round, j), Op: core.OpAdd, NewBlob: &hj})
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for k, w := range []struct {
			d  string
			ch []core.Change
		}{{da, cha}, {db, chb}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[k] = e.svc.WriteChanges(e.ctx, c, core.WriteChangesRequest{DraftID: w.d, Changes: w.ch})
			}()
		}
		close(start)
		wg.Wait()
		for k, err := range errs {
			if err != nil {
				t.Fatalf("upload round %d writer %d: %v", round, k, err)
			}
		}
	}
}

// The write transaction is READ COMMITTED whatever the database default
// says: with default_transaction_isolation = repeatable read, a writer
// that waited on the row the reclaim held would fail with a serialization
// error when the reclaim commits, instead of reading reclaimed_at and
// storing the content again.
func TestReuseReadCommittedWhateverTheDefault(t *testing.T) {
	e := prunable(t)
	c := e.agent("/kb/")
	reused := []byte("/kb/state/a.json v0\n")
	d := e.open(c, "rr").Draft.ID
	if rep := e.prune(); rep.Rows != 6 {
		t.Fatalf("prune %+v", rep)
	}
	e.advance(7*day + time.Minute)
	var db string
	must(t, e.pool.QueryRow(e.ctx, `SELECT current_database()`).Scan(&db))
	_, err := e.pool.Exec(e.ctx, `ALTER DATABASE `+pgx.Identifier{db}.Sanitize()+` SET default_transaction_isolation = 'repeatable read'`)
	must(t, err)
	e.pool.Reset()
	waited, errc := waitsOnBlobLock(e, "reclaim:locked", func() error { return writers[0].do(e, c, d, reused) })
	rep := e.reclaim()
	if !*waited {
		t.Fatalf("writer did not wait on its blobs FOR UPDATE (returned %v)", <-errc)
	}
	must(t, <-errc)
	if rep.Deleted != 6 {
		t.Fatalf("reclaim %+v", rep)
	}
	e.wantRevived(reused)
}

// waitsOnBlobLock runs write from inside the reclaim's hook at stage and
// returns from the hook only once write waits on a blobs row lock (polled
// in pg_stat_activity, up to 20s; waitsInHook's fixed 300ms is too short for
// a Resolve on a loaded machine). waited reports whether it did; write's
// error arrives on the channel after the reclaim has committed.
func waitsOnBlobLock(e *env, stage string, write func() error) (*bool, chan error) {
	waited := new(bool)
	errc := make(chan error, 1)
	e.svc.retentionHook = func(s string) {
		if s != stage {
			return
		}
		e.svc.retentionHook = nil
		done := make(chan struct{})
		go func() {
			defer close(done)
			errc <- write()
		}()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
			var n int
			_ = e.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			  AND wait_event_type = 'Lock' AND query LIKE '%FROM blobs%' AND query LIKE '%FOR UPDATE%'`).Scan(&n)
			if n > 0 {
				*waited = true
				return
			}
		}
	}
	return waited, errc
}

// copy_from reuses content the writer does not hold (#162 review).

// abandonedSource writes content into a draft and abandons it, so that the
// content's only references are the closed draft's rows. It returns the
// revision to copy from.
func (e *env) abandonedSource(c core.Caller, content []byte) core.CopySource {
	e.t.Helper()
	d := e.open(c, "source")
	p := fmt.Sprintf("/kb/src/%x.txt", h(string(content)))
	w := e.write(c, d.Draft.ID, 0, core.Change{Path: p, Op: core.OpAdd, Content: content})
	if _, err := e.svc.Abandon(e.ctx, c, d.Draft.ID, nil); err != nil {
		e.t.Fatalf("abandon: %v", err)
	}
	return core.CopySource{Path: p, Version: fmt.Sprintf("draft/%s@r%d", d.Draft.ID, w.Rev)}
}

// copier is one way a write copies content: WriteChanges or Resolve with
// copy_from. setup returns the draft and the path the copy lands at.
type copier struct {
	name  string
	setup func(e *env, c core.Caller, n int) (draft, path string)
	do    func(e *env, c core.Caller, draft, path string, src core.CopySource) error
}

var copiers = []copier{
	{name: "write", setup: func(e *env, c core.Caller, n int) (string, string) {
		return e.open(c, "copy").Draft.ID, fmt.Sprintf("/kb/dst/%d.txt", n)
	}, do: func(e *env, c core.Caller, draft, path string, src core.CopySource) error {
		_, err := e.svc.WriteChanges(e.ctx, c, core.WriteChangesRequest{DraftID: draft, ExpectedRev: e.draft(c, draft).Rev,
			Changes: []core.Change{{Path: path, Op: core.OpAdd, CopyFrom: &src}}})
		return err
	}},
	{name: "resolve", setup: func(e *env, c core.Caller, n int) (string, string) {
		p := fmt.Sprintf("/kb/dst/%d.txt", n)
		return e.conflicted(c, p), p
	}, do: func(e *env, c core.Caller, draft, path string, src core.CopySource) error {
		return resolveWith(e, c, draft, core.Resolution{Path: path, Take: core.TakeContent, CopyFrom: &src})
	}},
}

// blobCols reads the retention columns of content's blobs row.
func (e *env) blobCols(content []byte) [2]*time.Time {
	e.t.Helper()
	hh := h(string(content))
	var cols [2]*time.Time
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT reclaim_after, reclaimed_at FROM blobs WHERE sha256 = $1 AND level = $2`, hh[:], blobLevel).Scan(&cols[0], &cols[1]))
	return cols
}

func sameCols(a, b [2]*time.Time) bool {
	for i := range a {
		if (a[i] == nil) != (b[i] == nil) || (a[i] != nil && !a[i].Equal(*b[i])) {
			return false
		}
	}
	return true
}

func wantPruned(t *testing.T, err error, src core.CopySource) {
	t.Helper()
	ce := wantCode(t, err, apierr.VersionPruned)
	det, ok := ce.Details.(*core.VersionPrunedDetails)
	if !ok || det.Path != src.Path || det.Version != src.Version {
		t.Fatalf("details %#v, want path %s version %s", ce.Details, src.Path, src.Version)
	}
}

// A due row whose object is still stored is kept and cleared; one whose
// object is gone (a reclaim that deleted and did not commit, or one that
// committed) fails the copy with 410 VERSION_PRUNED {path, version} and
// changes nothing.
func TestReuseCopyFromMarkedContent(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	c := e.agent("/kb/")
	n := 0
	for _, cp := range copiers {
		for _, st := range []reclaimState{stateDue, stateHalfDone, stateReclaimed} {
			n++
			b := []byte(fmt.Sprintf("copy %s state %d\n", cp.name, st))
			src := e.abandonedSource(c, b)
			draft, path := cp.setup(e, c, n)
			rev := e.draft(c, draft).Rev
			e.mark(b, st)
			before := e.blobCols(b)
			err := cp.do(e, c, draft, path, src)
			if st == stateDue {
				must(t, err)
				e.wantRevived(b)
				if got := e.read(c, "draft/"+draft, path); !bytes.Equal(got.Content, b) {
					t.Fatalf("%s: read back %.30q", cp.name, got.Content)
				}
				continue
			}
			wantPruned(t, err, src)
			if got := e.draft(c, draft).Rev; got != rev {
				t.Fatalf("%s state %d: draft at rev %d after a failed copy, want %d", cp.name, st, got, rev)
			}
			if after := e.blobCols(b); !sameCols(before, after) {
				t.Fatalf("%s state %d: columns %v after a failed copy, want %v", cp.name, st, after, before)
			}
		}
	}
}

// The reclaim holds the due row of copied content and deletes its object
// while a copy waits for the lock: the copy then reads the row reclaimed
// and fails with VERSION_PRUNED; no acknowledged write points at the
// deleted object.
func TestReuseCopyFromWaitsForReclaim(t *testing.T) {
	for i, cp := range copiers {
		t.Run(cp.name, func(t *testing.T) {
			e := newRetEnv(t)
			c := e.agent("/kb/")
			b := []byte("reclaim first, copy " + cp.name + "\n")
			src := e.abandonedSource(c, b)
			draft, path := cp.setup(e, c, i)
			rev := e.draft(c, draft).Rev
			// past the abandoned draft's restore window: no reference left
			e.advance(core.DraftRestoreWindow + 2*day)
			e.remark(string(b))
			waited, errc := waitsOnBlobLock(e, "reclaim:locked", func() error { return cp.do(e, c, draft, path, src) })
			rep := e.reclaim()
			if !*waited {
				t.Fatalf("copy did not wait on its blobs FOR UPDATE (returned %v)", <-errc)
			}
			if rep.Deleted != 1 {
				t.Fatalf("reclaim %+v", rep)
			}
			wantPruned(t, <-errc, src)
			if got := e.draft(c, draft).Rev; got != rev {
				t.Fatalf("draft at rev %d after a failed copy, want %d", got, rev)
			}
		})
	}
}

// A three-way result whose content is already stored, marked and half
// deleted: the merge (commitMerge), the rebase and the stacked follow
// (followStack) that produce it store the object again before they commit
// their reference.
func TestReuseThreeWayResult(t *testing.T) {
	t.Run("follow", func(t *testing.T) {
		e := newEnv(t)
		e.repo("kb")
		a := e.agent("/kb/")
		base := "a\nb\nc\n"
		e.commit(a, put("/kb/log.md", base))
		da := e.open(a, "A").Draft.ID
		e.write(a, da, 0, modify("/kb/log.md", h(base), base+"x\n"))
		db := e.stack(a, da).Draft.ID
		e.write(a, db, 0, modify("/kb/log.md", h(base+"x\n"), base+"x\nimpl\n"))
		e.write(a, da, 1, modify("/kb/log.md", h(base+"x\n"), base+"x\nmore\n"))
		result := []byte(base + "x\nmore\nimpl\n")
		_, _, err := e.svc.putBlob(e.ctx, e.pool, result, blobLevel)
		must(t, err)
		e.mark(result, stateHalfDone)
		r, err := e.svc.Rebase(e.ctx, a, core.RebaseRequest{DraftID: db, ExpectedRev: 1})
		must(t, err)
		if len(r.AutoMerged) != 1 {
			t.Fatalf("follow %+v", r)
		}
		e.wantRevived(result)
		if f := e.read(a, "draft/"+db, "/kb/log.md"); !bytes.Equal(f.Content, result) {
			t.Fatalf("read %q", f.Content)
		}
	})
	for _, via := range []string{"merge", "rebase"} {
		t.Run(via, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			a := e.agent("/kb/")
			base := "a\nb\nc\n"
			e.commit(a, put("/kb/log.md", base))
			da, db := e.open(a, "A"), e.open(a, "B")
			wa := e.write(a, da.Draft.ID, 0, modify("/kb/log.md", h(base), base+"from a\n"))
			wb := e.write(a, db.Draft.ID, 0, modify("/kb/log.md", h(base), base+"from b\n"))
			_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: da.Draft.ID, Rev: wa.Rev})
			must(t, err)
			result := []byte(base + "from a\nfrom b\n")
			_, _, err = e.svc.putBlob(e.ctx, e.pool, result, blobLevel)
			must(t, err)
			e.mark(result, stateHalfDone)
			version := "main"
			if via == "merge" {
				m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: db.Draft.ID, Rev: wb.Rev})
				must(t, err)
				if len(m.AutoMerged) != 1 {
					t.Fatalf("merge %+v", m)
				}
			} else {
				r, err := e.svc.Rebase(e.ctx, a, core.RebaseRequest{DraftID: db.Draft.ID, ExpectedRev: wb.Rev})
				must(t, err)
				if len(r.AutoMerged) != 1 {
					t.Fatalf("rebase %+v", r)
				}
				version = "draft/" + db.Draft.ID
			}
			e.wantRevived(result)
			if f := e.read(a, version, "/kb/log.md"); !bytes.Equal(f.Content, result) {
				t.Fatalf("read %q", f.Content)
			}
		})
	}
}

// The merge archives the draft's content at its path's level
// (archiveOverlay); a marked row there is cleared under the lock.
func TestReuseMergeArchiveClearsMark(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	b := []byte("archived at merge\n")
	d := e.open(a, "A")
	w := e.write(a, d.Draft.ID, 0, put("/kb/x.md", string(b)))
	e.mark(b, stateDue)
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	e.wantRevived(b)
}

// AppendImported references blobs stored with PutBlob in earlier calls: a
// marked row whose object is there is cleared; content gone is BLOB_MISSING
// (the importer stores it again), and nothing is imported.
func TestReuseImportedBlobs(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	_, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "kb")
	must(t, err)
	var parents []string
	seq := 0
	for _, st := range []reclaimState{stateDue, stateHalfDone, stateReclaimed} {
		b := []byte(fmt.Sprintf("imported state %d\n", st))
		blob := e.blob(string(b))
		e.mark(b, st)
		sha := fmt.Sprintf("c%d", st)
		req := e.imported(sha, parents, addFile(fmt.Sprintf("/kb/i%d.md", st), blob, core.ModeFile))
		_, err := e.svc.AppendImported(e.ctx, e.admin, req)
		if st == stateDue {
			must(t, err)
			e.wantRevived(b)
			parents, seq = []string{sha}, seq+1
			continue
		}
		ce := wantCode(t, err, apierr.BlobMissing)
		if det, ok := ce.Details.(*core.BlobMissingDetails); !ok || len(det.Missing) != 1 || det.Missing[0].SHA256 != *blob {
			t.Fatalf("state %d: details %#v", st, ce.Details)
		}
		_, head, err := e.svc.refByName(e.ctx, e.pool, "legacy/kb")
		must(t, err)
		if head.HeadSeq != int64(seq) {
			t.Fatalf("state %d: legacy head %d, want %d", st, head.HeadSeq, seq)
		}
	}
}

// reviveBlobs locks its rows in (sha256, level) order, the order of
// ReclaimBlobs and PruneBatch: in the plan of reviveLockSQL, LockRows sits
// directly on a Sort by b.sha256, b.level (whatever order the pairs come
// in).
func TestReuseLockOrder(t *testing.T) {
	e := newEnv(t)
	sql := strings.NewReplacer("$1", `'{"\\x01","\\x02"}'::bytea[]`, "$2", `'{1,1}'::int2[]`).Replace(reviveLockSQL)
	rows, err := e.pool.Query(e.ctx, "EXPLAIN (COSTS OFF) "+sql)
	must(t, err)
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	must(t, err)
	plan := strings.Join(lines, "\n")
	lock, sort := strings.Index(plan, "LockRows"), strings.Index(plan, "Sort Key: b.sha256, b.level")
	if lock < 0 || sort < lock {
		t.Fatalf("rows not locked in (sha256, level) order:\n%s", plan)
	}
	if next := strings.Index(plan[lock:], "->"); next < 0 || !strings.HasPrefix(strings.TrimSpace(plan[lock+next+2:]), "Sort") {
		t.Fatalf("LockRows is not directly over the sort:\n%s", plan)
	}
}

// registerBlobs inserts its rows in (sha256, level) order, whatever order
// the items come in: while it waits on the higher row (held by another
// transaction's uncommitted insert), it already holds the lower one, so a
// third transaction inserting the lower row waits for it. Unsorted, it
// would hold nothing yet, and two writers inserting the same new rows in
// opposite orders could each hold one and wait for the other.
func TestRegisterBlobsInsertOrder(t *testing.T) {
	e := newEnv(t)
	lo, hi := []byte("order a\n"), []byte("order b\n")
	if hl, hh := h(string(lo)), h(string(hi)); bytes.Compare(hl[:], hh[:]) > 0 {
		lo, hi = hi, lo
	}
	item := func(b []byte) archiveItem {
		it := contentItem(blobAt{h(string(b)), blobLevel}, b)
		it.meta.level = blobLevel
		return it
	}
	insert := `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
	  VALUES ($1, $2, $3, $3, 0, $4, true, now()) ON CONFLICT DO NOTHING`
	ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
	defer cancel()
	// The level is in levels_used already, so registerBlobs inserts only blobs rows.
	must(t, e.svc.noteLevels(ctx, e.pool, []core.Level{blobLevel}))

	holder, err := e.pool.Begin(ctx)
	must(t, err)
	defer holder.Rollback(context.Background()) //nolint:errcheck
	hh := h(string(hi))
	_, err = holder.Exec(ctx, insert, hh[:], blobLevel, len(hi), gitBlobSHA1(hi))
	must(t, err)

	writer, err := e.pool.Begin(ctx)
	must(t, err)
	defer writer.Rollback(context.Background()) //nolint:errcheck
	done := make(chan error, 1)
	go func() {
		_, err := e.svc.registerBlobs(ctx, writer, []archiveItem{item(hi), item(lo)})
		done <- err
	}()
	waiting := false
	for i := 0; i < 500 && !waiting; i++ {
		var n int
		must(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
		  AND wait_event_type = 'Lock' AND query LIKE 'INSERT INTO blobs%'`).Scan(&n))
		waiting = n > 0
		if !waiting {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !waiting {
		t.Fatal("registerBlobs did not wait on the row the holder inserted")
	}
	probe, err := e.pool.Begin(ctx)
	must(t, err)
	_, err = probe.Exec(ctx, `SET LOCAL lock_timeout = '300ms'`)
	must(t, err)
	hl := h(string(lo))
	_, err = probe.Exec(ctx, insert, hl[:], blobLevel, len(lo), gitBlobSHA1(lo))
	_ = probe.Rollback(context.Background())
	if err == nil || !strings.Contains(err.Error(), "55P03") {
		t.Fatalf("inserting the lower row did not wait for registerBlobs (err %v): it was not inserted first", err)
	}
	must(t, holder.Rollback(ctx))
	must(t, <-done)
}

// A merge that changes the policy takes its blobs row locks before its
// UPDATE of policy_head (ReclaimBlobs holds blobs rows while it waits for
// policy_head FOR SHARE): when the reused rows are locked ("reuse:locked"),
// policy_head is still free.
func TestReuseBeforePolicyHead(t *testing.T) {
	p := newPolicyEnv(t)
	b := []byte("merged with a policy change\n")
	d, err := p.svc.OpenDraft(p.ctx, p.a3, core.OpenDraftRequest{Title: "policy and content"})
	must(t, err)
	w := p.write(p.a3, d.Draft.ID, 0, put(policyPath, vaultPolicy), put("/kb/low/new.md", string(b)))
	p.mark(b, stateDue)
	fired := false
	var probe error
	p.svc.reuseHook = func(string) {
		p.svc.reuseHook = nil
		fired = true
		ctx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
		defer cancel()
		tx, err := p.pool.Begin(ctx)
		if err != nil {
			probe = err
			return
		}
		defer tx.Rollback(context.Background()) //nolint:errcheck
		_, probe = tx.Exec(ctx, `SELECT 1 FROM policy_head WHERE one FOR SHARE NOWAIT`)
	}
	m, err := p.svc.Merge(p.ctx, p.a3, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	if !fired {
		t.Fatal("the merge did not lock the reused row")
	}
	if probe != nil {
		t.Fatalf("policy_head was locked when the merge locked its blobs rows: %v", probe)
	}
	if got := p.policyHead(); got != m.Seq {
		t.Fatalf("policy_head %d, want %d", got, m.Seq)
	}
	p.wantRevived(b)
}
