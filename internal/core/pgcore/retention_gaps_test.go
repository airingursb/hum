package pgcore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// R5 review test gaps (#144): blobs rows of one sha256 at several levels,
// a reclaim batch with some candidates referenced, per-object delete
// failures, the reclaim hold of another repo, and the path_id sweep cursor.

// blobRow is one blobs row as the reclaim step leaves it.
type blobRow struct {
	level        int16
	reclaimAfter *time.Time
	reclaimedAt  *time.Time
}

func (e *env) blobRows(content string) []blobRow {
	e.t.Helper()
	hh := h(content)
	rows, err := e.pool.Query(e.ctx, `SELECT level, reclaim_after, reclaimed_at FROM blobs WHERE sha256 = $1 ORDER BY level`, hh[:])
	must(e.t, err)
	defer rows.Close()
	var out []blobRow
	for rows.Next() {
		var r blobRow
		must(e.t, rows.Scan(&r.level, &r.reclaimAfter, &r.reclaimedAt))
		out = append(out, r)
	}
	must(e.t, rows.Err())
	return out
}

func (e *env) objectAt(content string, level int16) bool {
	e.t.Helper()
	ok, err := e.obj.Exists(e.ctx, blobKey(h(content), level, 0))
	must(e.t, err)
	return ok
}

// addLevel copies content's level-1 blobs row (reclaim_after included) to
// level and stores the object there, as a later writer at another
// confidentiality level would.
func (e *env) addLevel(content string, level int16) {
	e.t.Helper()
	hh := h(content)
	_, err := e.pool.Exec(e.ctx, `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, line_count,
	    scan_state, purged_at, reclaim_after, reclaimed_at, created_at)
	  SELECT sha256, $2, size, stored_size, compression, git_sha1, is_text, line_count, scan_state, purged_at, reclaim_after, reclaimed_at, created_at
	    FROM blobs WHERE sha256 = $1 AND level = $3`, hh[:], level, int16(blobLevel))
	must(e.t, err)
	must(e.t, e.obj.Put(e.ctx, blobKey(hh, level, 0), int64(len(content)), bytes.NewReader([]byte(content))))
}

// Gap 1: one sha256 with blobs rows at levels 0, 1 and 2, all due. Since R5
// (K-5 #177) the reference check is by (sha256, level): a reference from a
// path at level 1 (every path is, under the default policy) keeps the level
// 1 row and object; the copies at levels 0 and 2 are referenced at no level
// and level 1 has a live copy, so they go. With no reference every level
// goes. TestRetentionReclaimPerLevel covers other policies.
func TestRetentionReclaimLevelsBySHA(t *testing.T) {
	t.Run("referenced", func(t *testing.T) {
		// A main reference, written before the prune marks v0
		// (reclaimSetupRef); path_versions has no level.
		e, v0 := reclaimSetupRef(t, func(e *env, v0 string) { e.upsert("/kb/copy.txt", v0) })
		e.addLevel(v0, 0)
		e.addLevel(v0, 2)
		e.mustBeMarked(v0)
		e.advance(7*day + time.Minute)
		e.onlyRef(v0, "path_versions")
		rep := e.reclaim()
		if rep.Kept != 1 || rep.Deleted != 2 || rep.Failed != 0 || rep.Bytes != 2*int64(len(v0)) {
			t.Fatalf("reclaim %+v", rep)
		}
		rows := e.blobRows(v0)
		if len(rows) != 3 {
			t.Fatalf("blobs rows %+v", rows)
		}
		for _, r := range rows {
			kept := r.level == blobLevel
			if r.reclaimAfter != nil || (r.reclaimedAt == nil) != kept || e.objectAt(v0, r.level) != kept {
				t.Fatalf("level %d: reclaim_after %v reclaimed_at %v object %v", r.level, r.reclaimAfter, r.reclaimedAt, e.objectAt(v0, r.level))
			}
		}
		e.checkInvariants()
	})
	t.Run("unreferenced", func(t *testing.T) {
		e, v0 := reclaimSetup(t)
		e.addLevel(v0, 0)
		e.addLevel(v0, 2)
		e.advance(7*day + time.Minute)
		rep := e.reclaim()
		if rep.Deleted != 3 || rep.Kept != 0 || rep.Failed != 0 || rep.Bytes != 3*int64(len(v0)) {
			t.Fatalf("reclaim %+v", rep)
		}
		for _, r := range e.blobRows(v0) {
			if r.reclaimedAt == nil || !r.reclaimedAt.Equal(e.clock.Now()) || r.reclaimAfter != nil || e.objectAt(v0, r.level) {
				t.Fatalf("level %d: reclaim_after %v reclaimed_at %v object %v", r.level, r.reclaimAfter, r.reclaimedAt, e.objectAt(v0, r.level))
			}
		}
		e.checkInvariants()
	})
}

// fourPruned prunes v0..v3 of /kb/state/a.json (keep_versions 1); their
// blobs are due after the grace period.
func fourPruned(t *testing.T) (*env, func(int) string) {
	t.Helper()
	return fourPrunedRef(t, nil)
}

// fourPrunedRef is fourPruned with ref run after v0..v4 are written and
// before the prune marks v0..v3, so the references it makes reach the
// reclaim job's re-check (see reclaimSetupRef).
func fourPrunedRef(t *testing.T, ref func(e *env, content func(int) string)) (*env, func(int) string) {
	t.Helper()
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")
	e.versions("/kb/state/a.json", 5, time.Hour)
	content := func(i int) string { return fmt.Sprintf("/kb/state/a.json v%d\n", i) }
	if ref != nil {
		ref(e, content)
	}
	e.advance(2 * day)
	e.enqueue()
	if rep := e.prune(); rep.Rows != 4 {
		t.Fatalf("prune %+v", rep)
	}
	for i := 0; i < 4; i++ {
		e.mustBeMarked(content(i))
	}
	return e, content
}

// Gap 2: of four due blobs, v1 (another path on main) and v2 (an open
// draft) are referenced. Those keep their object with reclaim_after
// cleared; v0 and v3 are deleted with reclaimed_at set; the counts and
// bytes say so; a second round finds nothing.
func TestRetentionReclaimPartlyReferenced(t *testing.T) {
	e, content := fourPrunedRef(t, func(e *env, content func(int) string) {
		e.upsert("/kb/copy.txt", content(1))
		d := e.open(e.admin, "holds v2")
		e.write(e.admin, d.Draft.ID, 0, put("/kb/draft.txt", content(2)))
	})
	e.advance(7*day + time.Minute)
	rep := e.reclaim()
	if rep.Kept != 2 || rep.Deleted != 2 || rep.Failed != 0 || rep.SkippedHeld || rep.Bytes != int64(len(content(0))+len(content(3))) {
		t.Fatalf("reclaim %+v", rep)
	}
	for i := 0; i < 4; i++ {
		rows := e.blobRows(content(i))
		if len(rows) != 1 {
			t.Fatalf("v%d rows %+v", i, rows)
		}
		r := rows[0]
		kept := i == 1 || i == 2
		switch {
		case r.reclaimAfter != nil:
			t.Fatalf("v%d reclaim_after %v", i, r.reclaimAfter)
		case kept && (r.reclaimedAt != nil || !e.objectExists(content(i))):
			t.Fatalf("v%d kept: reclaimed_at %v object %v", i, r.reclaimedAt, e.objectExists(content(i)))
		case !kept && (r.reclaimedAt == nil || !r.reclaimedAt.Equal(e.clock.Now()) || e.objectExists(content(i))):
			t.Fatalf("v%d deleted: reclaimed_at %v object %v", i, r.reclaimedAt, e.objectExists(content(i)))
		}
	}
	if rep = e.reclaim(); rep.Kept+rep.Deleted+rep.Failed != 0 {
		t.Fatalf("second reclaim %+v", rep)
	}
	e.checkInvariants()
}

// keyFailStore fails Delete for the keys in fail.
type keyFailStore struct {
	*memStore
	mu      sync.Mutex
	fail    map[string]bool
	deletes map[string]int
}

func (f *keyFailStore) Delete(ctx context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes[key]++
	if f.fail[key] {
		return errors.New("delete failed")
	}
	return f.memStore.Delete(ctx, key)
}

// Gap 3: the delete of one object fails. It counts in Failed (not in
// Deleted or Bytes), its row keeps reclaim_after as it was and gets no
// reclaimed_at, the object is still there; the other objects of the batch
// go. The next round retries it and succeeds.
func TestRetentionReclaimDeleteFailsThenRetries(t *testing.T) {
	e, content := fourPruned(t)
	bad := blobKey(h(content(0)), blobLevel, 0)
	fs := &keyFailStore{memStore: e.obj, fail: map[string]bool{bad: true}, deletes: map[string]int{}}
	e.svc.objects = fs
	due := *e.blobRows(content(0))[0].reclaimAfter
	e.advance(7*day + time.Minute)
	rep := e.reclaim()
	if rep.Failed != 1 || rep.Deleted != 3 || rep.Kept != 0 || rep.Bytes != int64(len(content(1))+len(content(2))+len(content(3))) {
		t.Fatalf("reclaim %+v", rep)
	}
	r := e.blobRows(content(0))[0]
	if r.reclaimedAt != nil || r.reclaimAfter == nil || !r.reclaimAfter.Equal(due) || !e.objectExists(content(0)) {
		t.Fatalf("failed row: reclaim_after %v (was %v) reclaimed_at %v object %v", r.reclaimAfter, due, r.reclaimedAt, e.objectExists(content(0)))
	}
	if n := e.count64(`SELECT count(*) FROM blobs WHERE reclaimed_at IS NOT NULL`); n != 3 {
		t.Fatalf("reclaimed rows %d", n)
	}

	// Still failing: the next round tries it again, still Failed.
	e.advance(time.Minute)
	if rep = e.reclaim(); rep.Failed != 1 || rep.Deleted != 0 || rep.Kept != 0 {
		t.Fatalf("second round %+v", rep)
	}
	// Fixed: the next round deletes it.
	fs.mu.Lock()
	delete(fs.fail, bad)
	fs.mu.Unlock()
	e.advance(time.Minute)
	if rep = e.reclaim(); rep.Deleted != 1 || rep.Failed != 0 || rep.Kept != 0 || rep.Bytes != int64(len(content(0))) {
		t.Fatalf("retry %+v", rep)
	}
	r = e.blobRows(content(0))[0]
	if r.reclaimedAt == nil || !r.reclaimedAt.Equal(e.clock.Now()) || r.reclaimAfter != nil || e.objectExists(content(0)) {
		t.Fatalf("retried row: reclaim_after %v reclaimed_at %v", r.reclaimAfter, r.reclaimedAt)
	}
	fs.mu.Lock()
	tries := fs.deletes[bad]
	fs.mu.Unlock()
	if tries != 3 {
		t.Fatalf("delete of the failing object tried %d times, want 3", tries)
	}
	if rep = e.reclaim(); rep.Kept+rep.Deleted+rep.Failed != 0 {
		t.Fatalf("after retry %+v", rep)
	}
	e.checkInvariants()
}

// blobsSnapshot is every blobs row, for "nothing changed" checks.
func (e *env) blobsSnapshot() string {
	e.t.Helper()
	var s string
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT coalesce(string_agg(encode(sha256, 'hex') || ':' || level || ':' ||
	    coalesce(reclaim_after::text, '-') || ':' || coalesce(reclaimed_at::text, '-'), ',' ORDER BY sha256, level), '') FROM blobs`).Scan(&s))
	return s
}

// Gap 4: a hold on any repo, here one other than the repo whose content is
// due, skips the whole reclaim step: SkippedHeld, zero counts, no blobs row
// changed (not even the referenced candidate's reclaim_after), no object
// deleted. After the release the step runs as usual.
func TestRetentionReclaimSkippedForOtherRepoHold(t *testing.T) {
	// v1 is referenced from main before the prune marks it, so v1 is still
	// marked: without the hold the job would keep it and clear its
	// reclaim_after, which the snapshot below checks did not happen.
	e, content := fourPrunedRef(t, func(e *env, content func(int) string) { e.upsert("/kb/copy.txt", content(1)) })
	e.repo("other")
	e.advance(7*day + time.Minute)
	_, err := e.svc.HoldRetention(e.ctx, e.admin, core.RetentionHoldRequest{Repo: "other", Until: e.clock.Now().Add(day), Reason: "rollback window"})
	must(t, err)
	before := e.blobsSnapshot()
	rep := e.reclaim()
	if !rep.SkippedHeld || rep.Deleted+rep.Kept+rep.Failed != 0 || rep.Bytes != 0 {
		t.Fatalf("reclaim during hold %+v", rep)
	}
	if after := e.blobsSnapshot(); after != before {
		t.Fatalf("blobs changed during hold:\n%s\n%s", before, after)
	}
	for i := 0; i < 4; i++ {
		if !e.objectExists(content(i)) {
			t.Fatalf("v%d deleted during hold", i)
		}
	}
	st, err := e.svc.RetentionStatus(e.ctx, e.admin, "kb")
	must(t, err)
	if !st.ReclaimHeld || st.HoldUntil != nil {
		t.Fatalf("kb status %+v (reclaim held by other's hold, kb itself not held)", st)
	}

	_, err = e.svc.ReleaseRetention(e.ctx, e.admin, core.RetentionReleaseRequest{Repo: "other"})
	must(t, err)
	rep = e.reclaim()
	if rep.SkippedHeld || rep.Deleted != 3 || rep.Kept != 1 || rep.Failed != 0 {
		t.Fatalf("reclaim after release %+v", rep)
	}
	if !e.objectExists(content(1)) || e.objectExists(content(0)) {
		t.Fatal("objects after release")
	}
	e.checkInvariants()
}

// sweepState reads retention_progress of repo 1.
func (e *env) sweepState() (swept int64, target, cursor *int64) {
	e.t.Helper()
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT swept_rule_set_seq, sweep_target_seq, sweep_after_id FROM retention_progress WHERE repo_id = 1`).
		Scan(&swept, &target, &cursor))
	return swept, target, cursor
}

// queuedIDs lists the path_ids in retention_queue with reason.
func (e *env) queuedIDs(reason int16) []int64 {
	e.t.Helper()
	rows, err := e.pool.Query(e.ctx, `SELECT path_id FROM retention_queue WHERE reason = $1 ORDER BY path_id`, reason)
	must(e.t, err)
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		must(e.t, rows.Scan(&id))
		out = append(out, id)
	}
	must(e.t, rows.Err())
	return out
}

// Gap 5a/5b: the sweep resumes from sweep_after_id slice by slice (each
// slice queues exactly the next paths in path_id order); with a file count
// that is an exact multiple of the slice size the last full slice does not
// end the sweep, an empty one does.
func TestRetentionSweepCursorExactMultiple(t *testing.T) {
	e := newRetEnv(t)
	// Written before the rule set: only the sweep can queue them. With
	// merge.yaml (read, not matched) the repo has 4 files: 2 slices of 2.
	files := []string{"/kb/s/c", "/kb/s/a", "/kb/s/b"}
	for _, f := range files {
		e.upsert(f, "1")
	}
	head := e.rules("retention:\n  - paths: [\"s/**\"]\n    keep_versions: 1\n")
	ids := []int64{e.pathID(files[0]), e.pathID(files[1]), e.pathID(files[2]), e.pathID("/kb/.hum/merge.yaml")}
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			t.Fatalf("path ids not rising in write order: %v", ids)
		}
	}
	e.svc.ret.SweepPaths = 2

	// Slice 1: c, a. Cursor at a; target set; nothing swept yet.
	r, err := e.svc.EnqueueRetention(e.ctx, e.run(), 0)
	must(t, err)
	swept, target, cursor := e.sweepState()
	if r.SweptPaths != 2 || target == nil || *target != head || cursor == nil || *cursor != ids[1] || swept != 0 {
		t.Fatalf("slice 1 %+v: swept %d target %v cursor %v", r, swept, target, cursor)
	}
	if got := e.queuedIDs(queueRuleSet); fmt.Sprint(got) != fmt.Sprint(ids[:2]) {
		t.Fatalf("slice 1 queued %v want %v", got, ids[:2])
	}
	// Slice 2: b, merge.yaml, read from after the cursor. A full slice: the
	// sweep cannot know it is at the end, so it goes on.
	r, err = e.svc.EnqueueRetention(e.ctx, e.run(), 0)
	must(t, err)
	swept, target, cursor = e.sweepState()
	if r.SweptPaths != 2 || target == nil || cursor == nil || *cursor != ids[3] || swept != 0 {
		t.Fatalf("slice 2 %+v: swept %d target %v cursor %v", r, swept, target, cursor)
	}
	if got := e.queuedIDs(queueRuleSet); fmt.Sprint(got) != fmt.Sprint(ids[:3]) {
		t.Fatalf("slice 2 queued %v want %v", got, ids[:3])
	}
	// Slice 3: empty. Only now the sweep ends.
	r, err = e.svc.EnqueueRetention(e.ctx, e.run(), 0)
	must(t, err)
	swept, target, cursor = e.sweepState()
	if r.SweptPaths != 0 || target != nil || cursor != nil || swept != head {
		t.Fatalf("slice 3 %+v: swept %d target %v cursor %v", r, swept, target, cursor)
	}
	// Done: no further slice.
	r, err = e.svc.EnqueueRetention(e.ctx, e.run(), 0)
	must(t, err)
	if r.SweptPaths != 0 || r.Paths != 0 {
		t.Fatalf("after the sweep %+v", r)
	}
}

// Gap 5c: a paths row that commits after the sweep's cursor has passed its
// path_id (paths rows are inserted outside the merge transaction, so a
// smaller id can commit late) is not read by the sweep; the changeset that
// gives it a version is, and the next incremental pass queues it.
func TestRetentionSweepLatePathBehindCursor(t *testing.T) {
	e := newRetEnv(t)
	e.upsert("/kb/s/a", "1")
	e.upsert("/kb/s/b", "1")
	gapLow := e.pathID("/kb/s/b")
	// Leave a gap of path_ids, as a slow ensurePaths would.
	_, err := e.pool.Exec(e.ctx, `SELECT setval(pg_get_serial_sequence('paths', 'path_id'), $1)`, gapLow+100)
	must(t, err)
	e.upsert("/kb/s/c", "1")
	e.upsert("/kb/s/d", "1")
	head := e.rules("retention:\n  - paths: [\"s/**\"]\n    keep_versions: 1\n")
	// 5 files (a, b | c, d, merge.yaml): slices of 3 -> a b c, then d merge.yaml.
	e.svc.ret.SweepPaths = 3
	r, err := e.svc.EnqueueRetention(e.ctx, e.run(), 0)
	must(t, err)
	_, target, cursor := e.sweepState()
	if r.SweptPaths != 3 || target == nil || cursor == nil || *cursor != e.pathID("/kb/s/c") {
		t.Fatalf("slice 1 %+v cursor %v", r, cursor)
	}

	// The late row: path_id in the gap, below the cursor.
	late := gapLow + 50
	_, err = e.pool.Exec(e.ctx, `INSERT INTO paths (path_id, path, is_dir, parent_id, name, name_fold, depth) OVERRIDING SYSTEM VALUE
	  SELECT $1, '/kb/s/late', false, path_id, 'late', 'late', depth + 1 FROM paths WHERE path = '/kb/s' AND is_dir`, late)
	must(t, err)
	if late >= *cursor {
		t.Fatalf("late id %d not behind cursor %d", late, *cursor)
	}
	seq := e.upsert("/kb/s/late", "v1") // reuses the paths row
	if e.pathID("/kb/s/late") != late {
		t.Fatal("write did not reuse the late paths row")
	}

	// Next call: the incremental pass reads seq and queues the late path;
	// the sweep's second slice (d, merge.yaml) does not read it.
	r, err = e.svc.EnqueueRetention(e.ctx, e.run(), 0)
	must(t, err)
	swept, target, cursor := e.sweepState()
	if r.SweptPaths != 2 || target != nil || cursor != nil || swept != head || r.LastSeq != seq {
		t.Fatalf("slice 2 %+v: swept %d target %v cursor %v (late write at %d)", r, swept, target, cursor, seq)
	}
	if got := e.queuedIDs(queueChanged); fmt.Sprint(got) != fmt.Sprint([]int64{late}) {
		t.Fatalf("incremental queue %v want [%d]", got, late)
	}
	for _, p := range []string{"/kb/s/a", "/kb/s/b", "/kb/s/c", "/kb/s/d"} {
		if _, reason, ok := e.queueRow(p); !ok || reason != queueRuleSet {
			t.Fatalf("%s queue reason %d ok %v", p, reason, ok)
		}
	}
}
