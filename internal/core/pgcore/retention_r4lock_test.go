package pgcore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/airingursb/hum/internal/core"
)

// R5 against R4's lock order (#162, Airing): ReclaimBlobs runs READ
// COMMITTED, takes its blobs rows FOR UPDATE SKIP LOCKED in (sha256, level)
// order, deletes inside the transaction; PruneBatch takes audit_chain_head
// only after its blobs rows and sets reclaim_after at least the grace period
// ahead. These tests were written before R4's writer (reviveBlobs,
// reuse.go) and keep r4Lock as a stand-in on another connection, so they
// pin the job's side of the contract on their own (reuse_test.go runs the
// real writers against the job): it locks
// the content's blobs rows FOR UPDATE in (sha256, level) order and reads
// whether they are marked, as reviveBlobs does before it writes the object
// again and clears both columns (r4Revive).

// prunedContents is what prunable's first PruneBatch marks: v0..v2 of a and b.
func prunedContents() []string {
	var out []string
	for _, p := range []string{"a", "b"} {
		for i := 0; i < 3; i++ {
			out = append(out, fmt.Sprintf("/kb/state/%s.json v%d\n", p, i))
		}
	}
	return out
}

// r4Lock begins a writer transaction and locks content's blobs rows as R4
// does; it returns the transaction and whether any row is marked
// (reclaim_after or reclaimed_at set) as read under the lock.
func (e *env) r4Lock(ctx context.Context, content string) (pgx.Tx, bool, *time.Time) {
	e.t.Helper()
	tx, err := e.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	must(e.t, err)
	hh := h(content)
	var marked bool
	var reclaimedAt *time.Time
	if err := tx.QueryRow(ctx, `SELECT bool_or(reclaim_after IS NOT NULL OR reclaimed_at IS NOT NULL), max(reclaimed_at) FROM (
	    SELECT reclaim_after, reclaimed_at FROM blobs WHERE sha256 = $1 ORDER BY sha256, level FOR UPDATE) b`, hh[:]).Scan(&marked, &reclaimedAt); err != nil {
		_ = tx.Rollback(context.Background())
		e.t.Fatalf("r4 lock: %v", err)
	}
	return tx, marked, reclaimedAt
}

// r4Revive is the rest of R4's reuse: write the object again, clear both columns.
func (e *env) r4Revive(ctx context.Context, tx pgx.Tx, content string) error {
	hh := h(content)
	if err := e.obj.Put(ctx, blobKey(hh, blobLevel, 0), int64(len(content)), bytes.NewReader([]byte(content))); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE blobs SET reclaim_after = NULL, reclaimed_at = NULL WHERE sha256 = $1`, hh[:])
	return err
}

// A due blobs row an R4 writer holds is skipped without waiting: its object
// is not deleted and reclaimed_at is not set. Once the writer has cleared
// both columns and committed, the row is no longer due, so no later round
// deletes the object the writer's reference points at.
func TestRetentionReclaimSkipsR4WriterRow(t *testing.T) {
	e := prunable(t)
	if rep := e.prune(); rep.Rows != 6 {
		t.Fatalf("prune %+v", rep)
	}
	e.advance(7*day + time.Minute)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	reused := "/kb/state/a.json v1\n"
	w, marked, _ := e.r4Lock(ctx, reused)
	defer w.Rollback(context.Background()) //nolint:errcheck
	if !marked {
		t.Fatal("writer read the row unmarked")
	}
	must(t, e.r4Revive(ctx, w, reused))

	start := time.Now()
	rep, err := e.svc.ReclaimBlobs(ctx, e.run(), 0)
	must(t, err)
	if waited := time.Since(start); waited > 3*time.Second {
		t.Fatalf("reclaim waited %v for the writer's row", waited)
	}
	if rep.Deleted != 5 || rep.Kept != 0 || rep.Failed != 0 {
		t.Fatalf("reclaim with the writer's row locked %+v", rep)
	}
	if !e.objectExists(reused) {
		t.Fatal("object of the locked row deleted")
	}
	if r := e.blobRows(reused); len(r) != 1 || r[0].reclaimedAt != nil || r[0].reclaimAfter == nil {
		t.Fatalf("locked row changed by the reclaim: %+v", r)
	}
	must(t, w.Commit(ctx))

	e.advance(time.Hour)
	if rep = e.reclaim(); rep.Deleted+rep.Kept+rep.Failed != 0 {
		t.Fatalf("reclaim after the writer committed %+v", rep)
	}
	if r := e.blobRows(reused); len(r) != 1 || r[0].reclaimedAt != nil || r[0].reclaimAfter != nil {
		t.Fatalf("revived row %+v", r)
	}
	if !e.objectExists(reused) {
		t.Fatal("revived object gone")
	}
	for _, c := range prunedContents() {
		if c != reused && e.objectExists(c) {
			t.Fatalf("object %q left", c)
		}
	}
}

// The other order: the reclaim holds the rows and has deleted the objects
// (hook "reclaim:deleted", before the commit) when an R4 writer locks one
// of them. The writer waits on its FOR UPDATE, only for the commit (no
// deadlock: the reclaim takes nothing else afterwards), then reads
// reclaimed_at set and writes the object again.
func TestRetentionR4WriterWaitsForReclaimCommit(t *testing.T) {
	e := prunable(t)
	if rep := e.prune(); rep.Rows != 6 {
		t.Fatalf("prune %+v", rep)
	}
	e.advance(7*day + time.Minute)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	reused := "/kb/state/b.json v2\n"
	type seen struct {
		marked      bool
		reclaimedAt *time.Time
	}
	blocked, waitingOn, res, errc := waitsInHook(e, "reclaim:deleted", func() (seen, error) {
		w, marked, rd := e.r4Lock(ctx, reused)
		defer w.Rollback(context.Background()) //nolint:errcheck
		if err := e.r4Revive(ctx, w, reused); err != nil {
			return seen{}, err
		}
		return seen{marked, rd}, w.Commit(ctx)
	})
	rep := e.reclaim()
	if !*blocked {
		t.Fatal("writer did not wait for the reclaim")
	}
	if !strings.Contains(*waitingOn, "FOR UPDATE") || !strings.Contains(*waitingOn, "FROM blobs") {
		t.Fatalf("writer waited on %q, want its blobs FOR UPDATE", *waitingOn)
	}
	must(t, <-errc)
	got := <-res
	if rep.Deleted != 6 {
		t.Fatalf("reclaim %+v", rep)
	}
	if !got.marked || got.reclaimedAt == nil {
		t.Fatalf("writer read %+v under the lock, want reclaimed_at set", got)
	}
	if r := e.blobRows(reused); len(r) != 1 || r[0].reclaimedAt != nil || r[0].reclaimAfter != nil {
		t.Fatalf("revived row %+v", r)
	}
	if !e.objectExists(reused) {
		t.Fatal("writer's object missing")
	}
}

// explainReclaimDue is the plan of reclaimDueSQL, parameters as literals.
func explainReclaimDue(t *testing.T, e *env, now time.Time, limit int) string {
	t.Helper()
	sql := strings.NewReplacer("$1", "'"+now.Format(time.RFC3339Nano)+"'::timestamptz", "$2", strconv.Itoa(limit)).Replace(reclaimDueSQL)
	rows, err := e.pool.Query(e.ctx, "EXPLAIN (COSTS OFF) "+sql)
	must(t, err)
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	must(t, err)
	return strings.Join(lines, "\n")
}

// The due rows are locked in (sha256, level) order, R4's order: in the plan
// LockRows sits on a Sort by b.sha256, b.level. Which rows make the batch is
// still decided by reclaim_after: with limit 1, the row due longest goes
// first even when its hash sorts last.
func TestRetentionReclaimLockOrderMatchesR4(t *testing.T) {
	e := prunable(t)
	if rep := e.prune(); rep.Rows != 6 {
		t.Fatalf("prune %+v", rep)
	}
	e.advance(7*day + time.Minute)
	plan := explainReclaimDue(t, e, e.clock.Now(), 1000)
	lock, sort := strings.Index(plan, "LockRows"), strings.Index(plan, "Sort Key: b.sha256, b.level")
	if lock < 0 || sort < lock {
		t.Fatalf("due rows not locked in (sha256, level) order:\n%s", plan)
	}
	if next := strings.Index(plan[lock:], "->"); next < 0 || !strings.HasPrefix(strings.TrimSpace(plan[lock+next+2:]), "Sort") {
		t.Fatalf("LockRows is not directly over the sort:\n%s", plan)
	}

	last := ""
	for _, c := range prunedContents() {
		if hc, hl := h(c), h(last); last == "" || bytes.Compare(hc[:], hl[:]) > 0 {
			last = c
		}
	}
	hh := h(last)
	_, err := e.pool.Exec(e.ctx, `UPDATE blobs SET reclaim_after = reclaim_after - interval '1 hour' WHERE sha256 = $1`, hh[:])
	must(t, err)
	rep, err := e.svc.ReclaimBlobs(e.ctx, e.run(), 1)
	must(t, err)
	if rep.Deleted != 1 || e.objectExists(last) {
		t.Fatalf("limit 1 did not take the row due longest (%q): %+v", last, rep)
	}
	for _, c := range prunedContents() {
		if c != last && !e.objectExists(c) {
			t.Fatalf("limit 1 also deleted %q", c)
		}
	}
}

// The isolation level is written out, not taken from the database default.
// With default_transaction_isolation = repeatable read the reference
// re-check would read the snapshot of the transaction's first statement and
// miss a reference committed after the rows were locked (an R4 writer in
// this branch's terms: a draft that reuses the content without R4's lock);
// READ COMMITTED sees it and keeps the content.
func TestRetentionReclaimIsReadCommitted(t *testing.T) {
	e := prunable(t)
	if rep := e.prune(); rep.Rows != 6 {
		t.Fatalf("prune %+v", rep)
	}
	reused := "/kb/state/a.json v0\n"
	d := e.open(e.admin, "reuses a v0")
	e.advance(7*day + time.Minute)

	var db string
	must(t, e.pool.QueryRow(e.ctx, `SELECT current_database()`).Scan(&db))
	_, err := e.pool.Exec(e.ctx, `ALTER DATABASE `+pgx.Identifier{db}.Sanitize()+` SET default_transaction_isolation = 'repeatable read'`)
	must(t, err)
	e.pool.Reset()
	var iso string
	must(t, e.pool.QueryRow(e.ctx, `SHOW transaction_isolation`).Scan(&iso))
	if iso != "repeatable read" {
		t.Fatalf("database default isolation %q", iso)
	}

	// The reference is inserted straight into draft_files on another
	// connection and committed, not written through WriteChanges: with R4 a
	// writer reusing marked content first locks the same blobs row FOR
	// UPDATE and would wait here for the reclaim's commit while the reclaim
	// waits for this hook to return. A plain row insert stands for "a
	// reference committed after the rows were locked" with or without R4.
	var pathID int64
	must(t, e.pool.QueryRow(e.ctx, `SELECT path_id FROM paths WHERE path = '/kb/state/a.json'`).Scan(&pathID))
	hh := h(reused)
	var refErr error
	e.svc.retentionHook = func(s string) {
		if s != "reclaim:locked" {
			return
		}
		e.svc.retentionHook = nil
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		_, refErr = e.pool.Exec(ctx, `INSERT INTO draft_files (draft_id, path_id, base_blob, base_mode, new_blob, new_mode, rev)
		  VALUES ($1, $2, NULL, NULL, $3, $4, 1)`, d.Draft.ID, pathID, hh[:], int16(core.ModeFile))
	}
	rep := e.reclaim()
	must(t, refErr)
	if rep.Kept != 1 || rep.Deleted != 5 {
		t.Fatalf("reclaim %+v: the reference committed after the lock was not seen", rep)
	}
	if !e.objectExists(reused) {
		t.Fatal("object of the reused content deleted")
	}
	if r := e.blobRows(reused); len(r) != 1 || r[0].reclaimAfter != nil || r[0].reclaimedAt != nil {
		t.Fatalf("kept row %+v", r)
	}
}

// PruneBatch takes audit_chain_head only after its blobs rows (R4's
// writers take them in that order too): at hook "prune:blobs" the batch's
// blobs rows are locked and audit_chain_head is not; the audit entry is
// there after the commit.
func TestRetentionPruneAuditAfterBlobLocks(t *testing.T) {
	e := prunable(t)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	var stages []string
	var blobLocked, chainFree bool
	var probeErr error
	e.svc.retentionHook = func(s string) {
		stages = append(stages, s)
		if s != "prune:blobs" {
			return
		}
		probeErr = func() error {
			tx, err := e.pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(context.Background()) //nolint:errcheck
			hh := h("/kb/state/a.json v0\n")
			_, err = tx.Exec(ctx, `SELECT 1 FROM blobs WHERE sha256 = $1 FOR UPDATE NOWAIT`, hh[:])
			var pe *pgconn.PgError
			blobLocked = errors.As(err, &pe) && pe.Code == "55P03"
			if !blobLocked {
				return fmt.Errorf("blobs row: %v", err)
			}
			_ = tx.Rollback(ctx)
			tx2, err := e.pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx2.Rollback(context.Background()) //nolint:errcheck
			_, err = tx2.Exec(ctx, `SELECT 1 FROM audit_chain_head WHERE one FOR UPDATE NOWAIT`)
			chainFree = err == nil
			return err
		}()
	}
	rep := e.prune()
	e.svc.retentionHook = nil
	must(t, probeErr)
	if strings.Join(stages, ",") != "prune:locked,prune:blobs" {
		t.Fatalf("stages %v", stages)
	}
	if !blobLocked || !chainFree {
		t.Fatalf("at prune:blobs: blobs row locked %v, audit_chain_head free %v", blobLocked, chainFree)
	}
	if rep.Rows != 6 {
		t.Fatalf("prune %+v", rep)
	}
	if n := e.count64(`SELECT count(*) FROM audit_log WHERE action = 'retention.prune'`); n != 1 {
		t.Fatalf("audit rows %d", n)
	}
	e.checkInvariants()
}

// reclaim_after is at least now + the grace period: Grace zero in the
// config means core.RetentionGracePeriod; a row already marked later keeps
// its later time, one marked earlier is moved out to now + Grace, never
// left nearer.
func TestRetentionPruneReclaimAfterAtLeastGrace(t *testing.T) {
	e := prunable(t)
	e.svc.ret = withRetentionDefaults(RetentionConfig{Enabled: true, MinAge: day})
	if e.svc.ret.Grace != core.RetentionGracePeriod || e.svc.ret.Grace <= 0 {
		t.Fatalf("zero Grace became %v", e.svc.ret.Grace)
	}
	now := e.clock.Now()
	later, earlier := "/kb/state/a.json v0\n", "/kb/state/a.json v1\n"
	for c, at := range map[string]time.Time{later: now.Add(core.RetentionGracePeriod + 30*day), earlier: now.Add(time.Hour)} {
		hh := h(c)
		_, err := e.pool.Exec(e.ctx, `UPDATE blobs SET reclaim_after = $2 WHERE sha256 = $1`, hh[:], at)
		must(t, err)
	}
	if rep := e.prune(); rep.Rows != 6 {
		t.Fatalf("prune %+v", rep)
	}
	floor := now.Add(core.RetentionGracePeriod)
	for _, c := range prunedContents() {
		r := e.blobRows(c)
		if len(r) != 1 || r[0].reclaimAfter == nil {
			t.Fatalf("%q: %+v", c, r)
		}
		want := floor
		if c == later {
			want = now.Add(core.RetentionGracePeriod + 30*day)
		}
		if !r[0].reclaimAfter.Equal(want) {
			t.Fatalf("%q: reclaim_after %v, want %v", c, r[0].reclaimAfter, want)
		}
	}
	// Nothing is due before the grace period has passed.
	e.advance(core.RetentionGracePeriod - time.Minute)
	if rep := e.reclaim(); rep.Deleted+rep.Kept+rep.Failed != 0 {
		t.Fatalf("reclaim inside the grace period %+v", rep)
	}
}
