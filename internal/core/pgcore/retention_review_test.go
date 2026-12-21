package pgcore

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// R5 database review (#144): missing changeset times fail closed, each
// reference source of ReclaimBlobs on its own, and two job transactions
// never working on the same queue row or blob.

// A path whose interval ends have no changesets row is skipped and
// re-queued in an hour, not pruned as if replaced at the zero time; other
// paths of the batch are pruned as usual.
func TestRetentionMissingChangesetTime(t *testing.T) {
	e := newRetEnv(t)
	e.rules(kv2)
	old := e.versions("/kb/state/b.json", 5, time.Hour)
	e.advance(2 * day)
	// a.json: every version replaced less than MinAge (1 day) ago, so
	// nothing of it may go yet, whatever keep_versions says.
	seqs := e.versions("/kb/state/a.json", 5, time.Hour)
	e.enqueue()
	// Without the changesets row of seqs[1], row [s0,s1) has no replaced
	// time; read as the zero time it would pass the minimum age.
	_, err := e.pool.Exec(e.ctx, `DELETE FROM changesets WHERE ref_id = 1 AND seq = $1`, seqs[1])
	must(t, err)

	rep := e.prune()
	if rep.Rows != 3 || rep.Paths != 1 || rep.Requeued != 1 {
		t.Fatalf("prune %+v", rep)
	}
	if got := e.intervals("/kb/state/a.json"); len(got) != 5 || got[0][0] != seqs[0] {
		t.Fatalf("a.json intervals %v (should be untouched)", got)
	}
	if got := e.intervals("/kb/state/b.json"); len(got) != 2 || got[0][0] != old[3] {
		t.Fatalf("b.json intervals %v", got)
	}
	if pr := e.pruned("/kb/state/a.json"); len(pr) != 0 {
		t.Fatalf("a.json pruned ranges %+v", pr)
	}
	due, reason, ok := e.queueRow("/kb/state/a.json")
	if !ok || reason != queueTimer || !due.Equal(e.clock.Now().Add(time.Hour)) {
		t.Fatalf("a.json queue %v %d %v", due, reason, ok)
	}

	// Still missing later, when every row is old enough: still skipped.
	e.advance(2 * day)
	rep = e.prune()
	if rep.Rows != 0 || rep.Requeued != 1 {
		t.Fatalf("second prune %+v", rep)
	}
	if n := len(e.intervals("/kb/state/a.json")); n != 5 {
		t.Fatalf("a.json kept %d rows", n)
	}
	if n := e.count64(`SELECT count(*) FROM audit_log WHERE action = 'retention.prune'`); n != 1 {
		t.Fatalf("audit rows %d (only b.json's batch)", n)
	}
}

// reclaimSetup prunes v0 of /kb/state/a.json (keep_versions 1), which marks
// v0's blob for reclaim; the caller moves the clock past the grace period to
// make it due. It returns v0's content.
func reclaimSetup(t *testing.T) (*env, string) {
	t.Helper()
	return reclaimSetupRef(t, nil)
}

// reclaimSetupRef is reclaimSetup with ref run after v0 is written and before
// the prune marks it.
//
// The reclaim tests check the job's own branch "still referenced at the
// re-check, so keep": the content is marked, nothing revives it, and the job
// finds the reference. So a test's references are made before the mark (ref
// here, or the setup's order in the inline tests), or inserted as rows with
// SQL. A reference a normal write makes after the mark does not reach the
// job: with R4 (#162) the writer revives the content under the blobs row
// locks and clears reclaim_after (see TestRetentionReclaimSkipsR4WriterRow).
func reclaimSetupRef(t *testing.T, ref func(e *env, v0 string)) (*env, string) {
	t.Helper()
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")
	e.versions("/kb/state/a.json", 2, time.Hour)
	v0 := "/kb/state/a.json v0\n"
	if ref != nil {
		ref(e, v0)
	}
	e.advance(2 * day)
	e.enqueue()
	if rep := e.prune(); rep.Rows != 1 {
		t.Fatalf("prune %+v", rep)
	}
	e.mustBeMarked(v0)
	return e, v0
}

// mustBeMarked checks that every blobs row of content has reclaim_after set
// and is not reclaimed: the prune marked it even if it is referenced
// elsewhere, so the reclaim job is what decides.
func (e *env) mustBeMarked(content string) {
	e.t.Helper()
	hh := h(content)
	if n := e.count64(`SELECT count(*) FROM blobs WHERE sha256 = $1 AND (reclaim_after IS NULL OR reclaimed_at IS NOT NULL)`, hh[:]); n != 0 ||
		e.count64(`SELECT count(*) FROM blobs WHERE sha256 = $1`, hh[:]) == 0 {
		e.t.Fatalf("%q not marked for reclaim: %+v", content, e.blobRows(content))
	}
}

func (e *env) reclaim() core.ReclaimReport {
	e.t.Helper()
	rep, err := e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(e.t, err)
	return rep
}

// remark puts content's blob back in the reclaim queue, due now.
func (e *env) remark(content string) {
	e.t.Helper()
	hh := h(content)
	_, err := e.pool.Exec(e.ctx, `UPDATE blobs SET reclaim_after = $2 WHERE sha256 = $1`, hh[:], e.clock.Now())
	must(e.t, err)
}

func (e *env) objectExists(content string) bool {
	e.t.Helper()
	ok, err := e.obj.Exists(e.ctx, blobKey(h(content), blobLevel, 0))
	must(e.t, err)
	return ok
}

// onlyRef checks that content is referenced from the named table and from
// no other reference that counts (D42 Q1: open drafts and drafts closed
// within the restore window; the merged drafts that wrote main's versions
// still have rows, but they do not count), so the test really covers that
// source. Written independently of ReclaimBlobs' query.
func (e *env) onlyRef(content, table string) {
	e.t.Helper()
	hh := h(content)
	since := e.clock.Now().Add(-core.DraftRestoreWindow - day) // the window plus the skew day
	live := `draft_id IN (SELECT draft_id FROM drafts WHERE state BETWEEN 1 AND 4 OR (state IN (6, 7) AND closed_at > $2))`
	counts := map[string]int64{
		"path_versions":   e.count64(`SELECT count(*) FROM path_versions WHERE blob = $1 AND $2::timestamptz IS NOT NULL`, hh[:], since),
		"draft_files":     e.count64(`SELECT count(*) FROM draft_files WHERE (base_blob = $1 OR new_blob = $1) AND `+live, hh[:], since),
		"draft_file_revs": e.count64(`SELECT count(*) FROM draft_file_revs WHERE (base_blob = $1 OR new_blob = $1) AND `+live, hh[:], since),
		"draft_conflicts": e.count64(`SELECT count(*) FROM draft_conflicts WHERE (base_blob = $1 OR target_blob = $1 OR draft_blob = $1) AND `+live, hh[:], since),
		"uploads": e.count64(`SELECT count(*) FROM uploads WHERE sha256 = $1 AND state BETWEEN 1 AND 4 AND expires_at > $3 AND `+live,
			hh[:], since, e.clock.Now()),
	}
	for tbl, n := range counts {
		if (tbl == table) != (n > 0) {
			e.t.Fatalf("references of the content: %v, want only %s", counts, table)
		}
	}
}

// Each reference source on its own keeps the content; once it no longer
// counts (6.13 step 4, D42 Q1) the content is deleted.
func TestRetentionReclaimEachSource(t *testing.T) {
	// A live upload of an open draft; an expired upload does not count.
	t.Run("uploads", func(t *testing.T) {
		e, v0 := reclaimSetup(t)
		e.advance(7*day + time.Minute)
		d := e.open(e.admin, "upload")
		hh := h(v0)
		_, err := e.pool.Exec(e.ctx, `INSERT INTO uploads (upload_id, draft_id, key_id, sha256, size, state, staging_key, created_at, expires_at)
		  VALUES ('u_review', $1, 'k_review', $2, $3, 3, 'staging/x/u_review', $4, $5)`,
			d.Draft.ID, hh[:], len(v0), e.clock.Now(), e.clock.Now().Add(day))
		must(t, err)
		e.onlyRef(v0, "uploads")
		if rep := e.reclaim(); rep.Kept != 1 || rep.Deleted != 0 || !e.objectExists(v0) {
			t.Fatalf("live upload: %+v", rep)
		}
		e.advance(day + time.Minute) // the upload expires; the draft is still open
		e.remark(v0)
		if rep := e.reclaim(); rep.Deleted != 1 || e.objectExists(v0) {
			t.Fatalf("expired upload: %+v", rep)
		}
	})

	// A conflict row of an open draft, then of the same draft abandoned
	// (within the restore window), then past the window.
	t.Run("draft_conflicts", func(t *testing.T) {
		e, v0 := reclaimSetup(t)
		d := e.open(e.admin, "conflict")
		hh := h(v0)
		_, err := e.pool.Exec(e.ctx, `INSERT INTO draft_conflicts (draft_id, path_id, rev, kind, against, base_blob, target_blob, draft_blob, created_at)
		  VALUES ($1, $2, 0, 1, 'main@1', NULL, $3, NULL, $4)`, d.Draft.ID, e.pathID("/kb/state/a.json"), hh[:], e.clock.Now())
		must(t, err)
		e.advance(7*day + time.Minute)
		e.onlyRef(v0, "draft_conflicts")
		if rep := e.reclaim(); rep.Kept != 1 || rep.Deleted != 0 {
			t.Fatalf("open draft: %+v", rep)
		}
		_, err = e.svc.Abandon(e.ctx, e.admin, d.Draft.ID, nil)
		must(t, err)
		e.onlyRef(v0, "draft_conflicts")
		e.remark(v0)
		if rep := e.reclaim(); rep.Kept != 1 || rep.Deleted != 0 || !e.objectExists(v0) {
			t.Fatalf("abandoned, within the window: %+v", rep)
		}
		// Past the restore window but within the extra skew day: kept.
		e.advance(core.DraftRestoreWindow + time.Minute)
		e.remark(v0)
		if rep := e.reclaim(); rep.Kept != 1 || rep.Deleted != 0 || !e.objectExists(v0) {
			t.Fatalf("within the skew day: %+v", rep)
		}
		e.advance(day)
		e.remark(v0)
		if rep := e.reclaim(); rep.Deleted != 1 || e.objectExists(v0) {
			t.Fatalf("past the window: %+v", rep)
		}
	})

	// An old revision of an abandoned draft: rev 1 wrote v0, rev 2
	// replaced it, so only draft_file_revs still has v0. The draft is
	// written and abandoned before the prune marks v0 (reclaimSetupRef).
	t.Run("draft_file_revs", func(t *testing.T) {
		e, v0 := reclaimSetupRef(t, func(e *env, v0 string) {
			d := e.open(e.admin, "revs")
			w := e.write(e.admin, d.Draft.ID, 0, put("/kb/d.txt", v0))
			e.write(e.admin, d.Draft.ID, w.Rev, modify("/kb/d.txt", h(v0), "rev 2\n"))
			_, err := e.svc.Abandon(e.ctx, e.admin, d.Draft.ID, nil)
			must(t, err)
		})
		e.advance(7*day + time.Minute)
		e.onlyRef(v0, "draft_file_revs")
		if rep := e.reclaim(); rep.Kept != 1 || rep.Deleted != 0 || !e.objectExists(v0) {
			t.Fatalf("closed draft within the window: %+v", rep)
		}
		e.advance(core.DraftRestoreWindow)
		e.remark(v0)
		if rep := e.reclaim(); rep.Deleted != 1 || e.objectExists(v0) {
			t.Fatalf("past the window: %+v", rep)
		}
	})
}

// prunable sets up two paths with prunable rows, both queued and due.
func prunable(t *testing.T) *env {
	t.Helper()
	e := newRetEnv(t)
	e.rules(kv2)
	e.versions("/kb/state/a.json", 5, time.Hour)
	e.versions("/kb/state/b.json", 5, time.Hour)
	e.advance(2 * day)
	e.enqueue()
	return e
}

// waitsInHook runs second from inside the first job transaction's hook and
// reports whether it was still blocked 300ms later, and on which statement:
// the query text of the backend of this database that is waiting for a
// lock (pg_stat_activity), "" if none. second's result arrives on the
// returned channel once the first transaction has committed.
func waitsInHook[R any](e *env, stage string, second func() (R, error)) (*bool, *string, chan R, chan error) {
	blocked := new(bool)
	waitingOn := new(string)
	res := make(chan R, 1)
	errc := make(chan error, 1)
	e.svc.retentionHook = func(s string) {
		if s != stage {
			return
		}
		e.svc.retentionHook = nil
		done := make(chan struct{})
		go func() {
			defer close(done)
			r, err := second()
			res <- r
			errc <- err
		}()
		select {
		case <-done:
		case <-time.After(300 * time.Millisecond):
			*blocked = true
			_ = e.pool.QueryRow(e.ctx, `SELECT coalesce(string_agg(query, ' | '), '') FROM pg_stat_activity
			  WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(waitingOn)
		}
	}
	return blocked, waitingOn, res, errc
}

// Two PruneBatch calls of the same holder at once: the lease row the first
// one renewed is locked until it commits, so the second blocks on its first
// statement, the lease renewal (checked in pg_stat_activity), and only runs
// once the first has committed; it then finds the queue already handled.
// What this proves is that the lease serialises two batches: they never run
// side by side, so they cannot take the same queue row. It does not
// exercise FOR UPDATE SKIP LOCKED on the queue (the second batch never gets
// that far while the first is open); TestRetentionSkipLockedRows does.
func TestRetentionPruneSecondBatchWaitsOnLease(t *testing.T) {
	e := prunable(t)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	blocked, waitingOn, res, errc := waitsInHook(e, "prune:locked", func() (core.PruneReport, error) {
		return e.svc.PruneBatch(ctx, e.run(), "kb", 0)
	})
	first := e.prune()
	if !*blocked {
		t.Fatal("second batch did not wait for the first")
	}
	if !strings.HasPrefix(*waitingOn, "UPDATE leases ") {
		t.Fatalf("second batch waited on %q, want the lease renewal", *waitingOn)
	}
	must(t, <-errc)
	second := <-res
	if first.Rows != 6 || first.Paths != 2 || second.Rows != 0 || second.Paths != 0 || !second.Drained {
		t.Fatalf("first %+v second %+v", first, second)
	}
	if n := e.count64(`SELECT count(*) FROM pruned_ranges`); n != 2 {
		t.Fatalf("pruned ranges %d", n)
	}
	if n := e.count64(`SELECT count(*) FROM audit_log WHERE action = 'retention.prune'`); n != 1 {
		t.Fatalf("audit rows %d", n)
	}
	e.checkInvariants()
}

// Two ReclaimBlobs calls at once: likewise the second blocks on the lease
// renewal (its first statement) until the first commits, then finds no due
// blob; every object is deleted by the first only. As above, this proves
// serialisation by the lease, not SKIP LOCKED on blobs rows.
func TestRetentionReclaimSecondCallWaitsOnLease(t *testing.T) {
	e := prunable(t)
	if rep := e.prune(); rep.Rows != 6 {
		t.Fatalf("prune %+v", rep)
	}
	e.advance(7*day + time.Minute)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	blocked, waitingOn, res, errc := waitsInHook(e, "reclaim:locked", func() (core.ReclaimReport, error) {
		return e.svc.ReclaimBlobs(ctx, e.run(), 0)
	})
	first := e.reclaim()
	if !*blocked {
		t.Fatal("second reclaim did not wait for the first")
	}
	if !strings.HasPrefix(*waitingOn, "UPDATE leases ") {
		t.Fatalf("second reclaim waited on %q, want the lease renewal", *waitingOn)
	}
	must(t, <-errc)
	second := <-res
	if first.Deleted != 6 || second.Deleted+second.Kept+second.Failed != 0 {
		t.Fatalf("first %+v second %+v", first, second)
	}
	if n := e.count64(`SELECT count(*) FROM blobs WHERE reclaimed_at IS NOT NULL`); n != 6 {
		t.Fatalf("reclaimed rows %d", n)
	}
	e.checkInvariants()
}

// SKIP LOCKED: a queue row or a blobs row locked by another transaction
// (standing in for a second batch that got past the lease) is skipped
// without waiting; the rest of the batch goes on, and the skipped row is
// handled once the lock is gone. This is what proves that two batches never
// take the same row (不拿同一行): the locked queue row's path is untouched
// and its queue row survives the batch, the locked blob's object survives
// the reclaim, while every other row is handled.
func TestRetentionSkipLockedRows(t *testing.T) {
	e := prunable(t)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	other, err := e.pool.Begin(ctx)
	must(t, err)
	defer other.Rollback(context.Background()) //nolint:errcheck
	_, err = other.Exec(ctx, `SELECT 1 FROM retention_queue WHERE path_id = $1 FOR UPDATE`, e.pathID("/kb/state/a.json"))
	must(t, err)
	rep, err := e.svc.PruneBatch(ctx, e.run(), "kb", 0)
	must(t, err)
	if rep.Rows != 3 || rep.Paths != 1 || len(e.intervals("/kb/state/a.json")) != 5 || len(e.intervals("/kb/state/b.json")) != 2 {
		t.Fatalf("prune with a.json locked %+v", rep)
	}
	if _, _, ok := e.queueRow("/kb/state/a.json"); !ok {
		t.Fatal("locked queue row was handled")
	}
	must(t, other.Rollback(ctx))
	if rep = e.prune(); rep.Rows != 3 || len(e.intervals("/kb/state/a.json")) != 2 {
		t.Fatalf("prune after unlock %+v", rep)
	}

	// The same for a due blobs row.
	e.advance(7*day + time.Minute)
	locked := "/kb/state/b.json v0\n"
	hh := h(locked)
	other, err = e.pool.Begin(ctx)
	must(t, err)
	defer other.Rollback(context.Background()) //nolint:errcheck
	_, err = other.Exec(ctx, `SELECT 1 FROM blobs WHERE sha256 = $1 FOR UPDATE`, hh[:])
	must(t, err)
	rr, err := e.svc.ReclaimBlobs(ctx, e.run(), 0)
	must(t, err)
	if rr.Deleted != 5 || !e.objectExists(locked) {
		t.Fatalf("reclaim with one blob locked %+v", rr)
	}
	must(t, other.Rollback(ctx))
	if rr = e.reclaim(); rr.Deleted != 1 || e.objectExists(locked) {
		t.Fatalf("reclaim after unlock %+v", rr)
	}
	for i := 0; i < 3; i++ {
		for _, p := range []string{"a", "b"} {
			if c := fmt.Sprintf("/kb/state/%s.json v%d\n", p, i); e.objectExists(c) {
				t.Fatalf("object %q left", c)
			}
		}
	}
	e.checkInvariants()
}
