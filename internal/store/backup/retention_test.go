package backup

import (
	"context"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// The prune job's state from migration 0003 survives export and restore:
// retention_queue is a snapshot table taken with retention_progress, so a
// restore gets the queue as of the newest export (rows dropped or moved
// since the first export stay dropped or moved), and the new columns of
// retention_progress and repos come along through row_to_json.
func TestExportRestoreRetentionState(t *testing.T) {
	ctx := context.Background()
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := newWorld(t, pgtest.New(t), objects)
	s := buildHistory(t, src)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := src.db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	// State the v0.2 job would leave: app is half way through a rule
	// change sweep and has three queued paths; kb is held.
	exec(`INSERT INTO retention_progress (repo_id, last_seq, swept_rule_set_seq, sweep_target_seq, sweep_after_id)
	      SELECT repo_id, 5, 2, 3, (SELECT path_id FROM paths WHERE path = '/app/main.go') FROM repos WHERE name = 'app'`)
	exec(`INSERT INTO retention_progress (repo_id, last_seq) SELECT repo_id, 9 FROM repos WHERE name = 'kb'`)
	exec(`INSERT INTO retention_queue (repo_id, path_id, due_at, reason)
	      SELECT r.repo_id, p.path_id, timestamptz '2026-12-01 00:00:00+00' + p.path_id * interval '1 hour', 1 + (p.path_id % 4)::smallint
	        FROM repos r JOIN paths p ON p.path LIKE r.prefix || '%' AND NOT p.is_dir
	       WHERE r.name = 'app' AND p.path IN ('/app/main.go', '/app/run.sh', '/app/.hum/merge.yaml')`)
	exec(`UPDATE repos SET retention_hold_until = timestamptz '2027-01-01 00:00:00+00', retention_hold_reason = 'rollback window'
	       WHERE name = 'kb'`)
	queued := func() int64 {
		t.Helper()
		var n int64
		if err := src.db.Pool.QueryRow(ctx, `SELECT count(*) FROM retention_queue`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := queued(); n != 3 {
		t.Fatalf("queued %d paths, want 3", n)
	}

	w1, err := Export(ctx, src.db.Pool, objects, "bk", Watermark{})
	if err != nil {
		t.Fatal(err)
	}
	dst1 := newWorld(t, pgtest.New(t), objects)
	if err := Restore(ctx, dst1.db.Pool, objects, "bk"); err != nil {
		t.Fatal(err)
	}
	compare(t, src, dst1, s)

	// The job moves on: one path done, one re-queued later, a new one
	// queued, the sweep finished, the hold released. The incremental
	// export must carry the new snapshot, not add to the old one.
	exec(`DELETE FROM retention_queue WHERE path_id = (SELECT path_id FROM paths WHERE path = '/app/run.sh')`)
	exec(`UPDATE retention_queue SET due_at = due_at + interval '1 day', reason = 4
	       WHERE path_id = (SELECT path_id FROM paths WHERE path = '/app/main.go')`)
	exec(`INSERT INTO retention_queue (repo_id, path_id, due_at, reason)
	      SELECT r.repo_id, p.path_id, timestamptz '2026-12-24 12:00:00+00', 3
	        FROM repos r, paths p WHERE r.name = 'kb' AND p.path = '/kb/x.md'`)
	exec(`UPDATE retention_progress SET swept_rule_set_seq = 3, sweep_target_seq = NULL, sweep_after_id = NULL
	       WHERE repo_id = (SELECT repo_id FROM repos WHERE name = 'app')`)
	exec(`UPDATE repos SET retention_hold_until = NULL, retention_hold_reason = NULL WHERE name = 'kb'`)
	if n := queued(); n != 3 {
		t.Fatalf("queued %d paths after the second round, want 3", n)
	}
	if _, err := Export(ctx, src.db.Pool, objects, "bk", w1); err != nil {
		t.Fatal(err)
	}
	idx, err := ReadIndex(ctx, objects, "bk")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range idx.Exports {
		var m Manifest
		if err := getJSON(ctx, objects, manifestKey("bk", e.ID), &m); err != nil {
			t.Fatal(err)
		}
		tf, ok := findTable(m, "retention_queue")
		if !ok || tf.Mode != ModeSnapshot || tf.Rows != 3 {
			t.Fatalf("export %s: retention_queue %+v (found %v), want a 3-row snapshot", e.ID, tf, ok)
		}
	}
	dst2 := newWorld(t, pgtest.New(t), objects)
	if err := Restore(ctx, dst2.db.Pool, objects, "bk"); err != nil {
		t.Fatal(err)
	}
	compare(t, src, dst2, s)
	var gone, moved int64
	if err := dst2.db.Pool.QueryRow(ctx, `SELECT
	    count(*) FILTER (WHERE p.path = '/app/run.sh'),
	    count(*) FILTER (WHERE p.path = '/app/main.go' AND q.reason = 4)
	  FROM retention_queue q JOIN paths p USING (path_id)`).Scan(&gone, &moved); err != nil {
		t.Fatal(err)
	}
	if gone != 0 || moved != 1 {
		t.Fatalf("restored queue: done path rows %d (want 0), re-queued rows %d (want 1)", gone, moved)
	}
}
