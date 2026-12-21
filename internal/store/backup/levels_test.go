package backup

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The confidentiality level state from migration 0004 survives export and
// restore: compiled policies, the policy head they are versioned by, the
// levels ever written and a half-done backfill job with its cursor, plus
// repos.export_max_level through row_to_json. All five tables are
// snapshots, so an incremental export replaces them rather than adding to
// them, and the policy head seeded by 0004 in the target is replaced.
func TestExportRestoreLevelState(t *testing.T) {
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

	// State the v0.2 merge and backfill would leave: kb's policy moved
	// /kb/deep/ to level 2 at seq 4 with a label condition, the backfill
	// is in phase 1 at some path, level 2 has been written once, and app
	// may export up to level 1. Whether level 1 is in levels_used depends
	// on whether the write path records levels (it does from K-2 on), so
	// the test reads the table before export and compares row sets after
	// restore instead of fixing a row count.
	exec(`INSERT INTO policy_sets (repo_id, source_seq, default_level, rule_count, file_sha256, created_at)
	      SELECT repo_id, 4, 1, 2, '\x0102'::bytea, timestamptz '2026-12-01 10:00:00+00' FROM repos WHERE name = 'kb'`)
	exec(`INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, level, agent_read, agent_labels)
	      SELECT repo_id, 4, 0, '/kb/deep/', 2, 2, '{"account": "compliant", "team": "a"}'::jsonb FROM repos WHERE name = 'kb'`)
	exec(`INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, level, agent_read)
	      SELECT repo_id, 4, 1, '/kb/deep/a/', NULL, 3 FROM repos WHERE name = 'kb'`)
	exec(`UPDATE policy_head SET version = 4, updated_at = timestamptz '2026-12-01 10:00:00+00'`)
	exec(`INSERT INTO levels_used (level, first_used) VALUES (2, timestamptz '2026-12-01 10:00:01+00') ON CONFLICT (level) DO NOTHING`)
	exec(`INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, phase, cursor_path, copied, skipped, last_error, created_at)
	      VALUES ('j_01', '/kb/deep/', 1, 2, 4, 2, 1, 7, 3, 1, 'copy timed out', timestamptz '2026-12-01 10:00:00+00')`)
	exec(`UPDATE repos SET export_max_level = 1 WHERE name = 'app'`)

	used1 := levelsUsed(t, src.db.Pool)
	if !slices.ContainsFunc(used1, func(r string) bool { return strings.HasPrefix(r, "2 ") }) {
		t.Fatalf("source levels_used %v, want level 2 in it", used1)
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
	if got := levelsUsed(t, dst1.db.Pool); !slices.Equal(got, used1) {
		t.Fatalf("restored levels_used %v, want %v as exported", got, used1)
	}

	// The job finishes, a second policy change supersedes the first, the
	// head moves. The incremental export must carry the new snapshots.
	exec(`UPDATE reclassify_jobs SET state = 4, finished_at = timestamptz '2026-12-02 09:00:00+00', last_error = NULL WHERE job_id = 'j_01'`)
	exec(`INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, created_at)
	      VALUES ('j_02', '/kb/deep/', 2, 1, 6, 1, timestamptz '2026-12-02 09:00:00+00')`)
	exec(`INSERT INTO policy_sets (repo_id, source_seq, default_level, rule_count, created_at)
	      SELECT repo_id, 6, NULL, 0, timestamptz '2026-12-02 09:00:00+00' FROM repos WHERE name = 'kb'`)
	exec(`UPDATE policy_head SET version = 6, updated_at = timestamptz '2026-12-02 09:00:00+00'`)
	exec(`UPDATE repos SET export_max_level = NULL WHERE name = 'app'`)
	exec(`UPDATE repos SET export_max_level = 0 WHERE name = 'docs'`)
	used2 := levelsUsed(t, src.db.Pool)
	if _, err := Export(ctx, src.db.Pool, objects, "bk", w1); err != nil {
		t.Fatal(err)
	}
	idx, err := ReadIndex(ctx, objects, "bk")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"policy_sets": 2, "policy_rules": 2, "policy_head": 1, "levels_used": int64(len(used2)), "reclassify_jobs": 2}
	last := idx.Exports[len(idx.Exports)-1]
	var m Manifest
	if err := getJSON(ctx, objects, manifestKey("bk", last.ID), &m); err != nil {
		t.Fatal(err)
	}
	for name, rows := range want {
		tf, ok := findTable(m, name)
		if !ok || tf.Mode != ModeSnapshot || tf.Rows != rows {
			t.Errorf("export %s: %s %+v (found %v), want a %d-row snapshot", last.ID, name, tf, ok, rows)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	dst2 := newWorld(t, pgtest.New(t), objects)
	if err := Restore(ctx, dst2.db.Pool, objects, "bk"); err != nil {
		t.Fatal(err)
	}
	compare(t, src, dst2, s)
	if got := levelsUsed(t, dst2.db.Pool); !slices.Equal(got, used2) {
		t.Fatalf("restored levels_used %v, want %v as exported", got, used2)
	}
	var version int64
	var labels string
	var jobs, held int64
	if err := dst2.db.Pool.QueryRow(ctx, `SELECT
	    (SELECT version FROM policy_head),
	    (SELECT agent_labels->>'account' FROM policy_rules WHERE prefix = '/kb/deep/'),
	    (SELECT count(*) FROM reclassify_jobs WHERE state IN (1, 2)),
	    (SELECT count(*) FROM repos WHERE export_max_level IS NOT NULL)`).Scan(&version, &labels, &jobs, &held); err != nil {
		t.Fatal(err)
	}
	if version != 6 || labels != "compliant" || jobs != 1 || held != 1 {
		t.Fatalf("restored: policy head %d (want 6), labels %q, open jobs %d (want 1), repos with export_max_level %d (want 1)",
			version, labels, jobs, held)
	}

	// A target whose policy head moved past the seed is not empty.
	dst3 := newWorld(t, pgtest.New(t), objects)
	if _, err := dst3.db.Pool.Exec(ctx, `UPDATE policy_head SET version = 1`); err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, dst3.db.Pool, objects, "bk"); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("restore into a target with a moved policy head: %v, want a not-empty error", err)
	}
}

// levelsUsed returns the rows of levels_used as "level first_used",
// ordered by level, so two databases can be compared row for row.
func levelsUsed(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT level, first_used FROM levels_used ORDER BY level`)
	if err != nil {
		t.Fatalf("read levels_used: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var level int16
		var first time.Time
		if err := rows.Scan(&level, &first); err != nil {
			t.Fatalf("scan levels_used: %v", err)
		}
		out = append(out, fmt.Sprintf("%d %s", level, first.UTC().Format(time.RFC3339Nano)))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read levels_used: %v", err)
	}
	return out
}

// policy_head must hold exactly one row after restore. Restore clears the
// seed row the migration put in the target, so an export made while the
// source had no row (only possible by hand) is refused instead of leaving
// a database whose requests have no policy version to compare.
func TestRestoreRefusesMissingPolicyHead(t *testing.T) {
	ctx := context.Background()
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := newWorld(t, pgtest.New(t), objects)
	buildHistory(t, src)
	if _, err := src.db.Pool.Exec(ctx, `DELETE FROM policy_head`); err != nil {
		t.Fatal(err)
	}
	if _, err := Export(ctx, src.db.Pool, objects, "bk", Watermark{}); err != nil {
		t.Fatal(err)
	}
	dst := newWorld(t, pgtest.New(t), objects)
	err = Restore(ctx, dst.db.Pool, objects, "bk")
	if err == nil || !strings.Contains(err.Error(), "policy_head has 0 rows") {
		t.Fatalf("restore without a policy_head row: %v, want refused", err)
	}
	// The failed restore rolled back: the target still has its seed row.
	var n int64
	if err := dst.db.Pool.QueryRow(ctx, `SELECT count(*) FROM policy_head WHERE version = 0`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("target policy_head after refused restore: %d rows, %v; want the seed row", n, err)
	}
}
