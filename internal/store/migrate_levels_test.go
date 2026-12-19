package store_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// TestMigrate0004UpDownUp: 0004 applies on a schema at 0003 that already
// has v0.1 rows (level-1 blobs, a repo), records the levels already in
// blobs, changes only the three column comments it means to change, its Down
// puts the schema back exactly as 0003 left it, and it applies again after
// that.
func TestMigrate0004UpDownUp(t *testing.T) {
	ctx := context.Background()
	db := pgtest.NewEmpty(t)
	exec := func(sql string, args ...any) error {
		t.Helper()
		_, err := db.Pool.Exec(ctx, sql, args...)
		return err
	}
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if err := exec(sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	if err := store.MigrateUpTo(ctx, db.Pool, 3); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	for _, tbl := range []string{"policy_sets", "policy_rules", "policy_head", "levels_used", "reclassify_jobs"} {
		if hasLine(before, "table "+tbl+" ") {
			t.Fatalf("%s exists before 0004", tbl)
		}
	}
	// What a v0.1 deployment has: a repo and blobs, all at level 1. Two
	// rows for the same level must give one levels_used row.
	mustExec(`INSERT INTO repos (repo_id, prefix, name, mode, created_at) VALUES (1, '/kb/', 'kb', 1, now())`)
	for _, h := range []string{"\\x01", "\\x02"} {
		mustExec(`INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
		          VALUES ($1::text::bytea, 1, 3, 3, 0, '\x00'::bytea, true, now())`, h)
	}

	if v, err := store.Migrate(ctx, db.Pool, nil); err != nil || v != 4 {
		t.Fatalf("up = %d, %v; want 4", v, err)
	}
	up := schemaShape(t, db)
	for _, want := range []string{
		"table policy_sets -- One row each time",
		"column policy_sets.default_level smallint -- Repo-wide level",
		"column policy_sets.file_sha256 bytea -- Content hash",
		"constraint policy_sets.policy_sets_pkey PRIMARY KEY (repo_id, source_seq)",
		"table policy_rules -- Compiled rules",
		"column policy_rules.prefix text NOT NULL -- Absolute directory prefix",
		"column policy_rules.level smallint -- Level id",
		"column policy_rules.agent_read smallint NOT NULL DEFAULT 1 -- Session keys only",
		"column policy_rules.agent_labels jsonb -- ",
		"constraint policy_rules.policy_rules_pkey PRIMARY KEY (repo_id, source_seq, ord)",
		"table policy_head -- Single row",
		"column policy_head.one boolean NOT NULL DEFAULT true -- ",
		"column policy_head.version bigint NOT NULL -- main seq",
		"table levels_used -- Level ids",
		"constraint levels_used.levels_used_pkey PRIMARY KEY (level)",
		"table reclassify_jobs -- Backfill after a level change",
		"column reclassify_jobs.state smallint NOT NULL -- 1 pending",
		"column reclassify_jobs.cursor_path bigint NOT NULL DEFAULT 0 -- Last paths.path_id",
		"index reclassify_open CREATE INDEX reclassify_open ON " + db.Schema + ".reclassify_jobs USING btree (state, created_at) WHERE (state = ANY (ARRAY[1, 2]))",
		"index reclassify_prefix CREATE INDEX reclassify_prefix ON " + db.Schema + ".reclassify_jobs USING btree (prefix, source_seq)",
		"column repos.export_max_level smallint -- Highest level a git export",
		"column access_keys.max_level smallint NOT NULL DEFAULT 1 -- Highest confidentiality level the key may read or write",
		"column blobs.level smallint NOT NULL -- Confidentiality level id from the deployment level config",
		"column uploads.staging_key text NOT NULL -- Object storage key staging/l{level}/",
	} {
		if !hasLine(up, want) {
			t.Errorf("after up: no line starting with %q", want)
		}
	}
	// Up may only add, except for the three column comments it rewrites.
	onlyBefore, _ := shapeDiff(before, up)
	onlyBefore = slices.DeleteFunc(onlyBefore, func(l string) bool {
		return strings.HasPrefix(l, "column access_keys.max_level ") ||
			strings.HasPrefix(l, "column blobs.level ") ||
			strings.HasPrefix(l, "column uploads.staging_key ")
	})
	if len(onlyBefore) > 0 {
		t.Errorf("0004 Up removed or changed:\n  %s", strings.Join(onlyBefore, "\n  "))
	}
	if t.Failed() {
		t.FailNow()
	}

	// Seeded rows.
	var levels []int16
	rows, err := db.Pool.Query(ctx, `SELECT level FROM levels_used ORDER BY level`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var l int16
		if err := rows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		levels = append(levels, l)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(levels, []int16{1}) {
		t.Fatalf("levels_used = %v, want [1]", levels)
	}
	var version int64
	if err := db.Pool.QueryRow(ctx, `SELECT version FROM policy_head`).Scan(&version); err != nil || version != 0 {
		t.Fatalf("policy_head.version = %d, %v; want 0", version, err)
	}
	var exportMax *int16
	if err := db.Pool.QueryRow(ctx, `SELECT export_max_level FROM repos WHERE repo_id = 1`).Scan(&exportMax); err != nil || exportMax != nil {
		t.Fatalf("existing repo export_max_level = %v, %v; want NULL", exportMax, err)
	}

	// Constraints.
	if err := exec(`INSERT INTO policy_head (one, version, updated_at) VALUES (false, 1, now())`); err == nil {
		t.Error("a second policy_head row was accepted")
	}
	mustExec(`INSERT INTO policy_sets (repo_id, source_seq, default_level, rule_count, created_at) VALUES (1, 5, 1, 2, now())`)
	mustExec(`INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, level, agent_read, agent_labels)
	          VALUES (1, 5, 0, '/kb/meetings/', 2, 2, '{"account":"compliant"}')`)
	mustExec(`INSERT INTO policy_rules (repo_id, source_seq, ord, prefix) VALUES (1, 5, 1, '/kb/meetings/public/')`)
	if err := exec(`INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, agent_read) VALUES (1, 5, 2, '/kb/x/', 2)`); err == nil {
		t.Error("agent_read = 2 without agent_labels was accepted")
	}
	if err := exec(`INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, agent_read) VALUES (1, 5, 2, '/kb/x/', 4)`); err == nil {
		t.Error("agent_read = 4 was accepted")
	}
	mustExec(`INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, created_at)
	          VALUES ('j_1', '/kb/meetings/', 1, 2, 5, 1, now())`)
	var phase int16
	var cursor, copied, skipped int64
	if err := db.Pool.QueryRow(ctx, `SELECT phase, cursor_path, copied, skipped FROM reclassify_jobs WHERE job_id = 'j_1'`).
		Scan(&phase, &cursor, &copied, &skipped); err != nil {
		t.Fatal(err)
	}
	if phase != 1 || cursor != 0 || copied != 0 || skipped != 0 {
		t.Fatalf("new job defaults: phase %d cursor %d copied %d skipped %d", phase, cursor, copied, skipped)
	}

	// Down is only safe before any level other than 1 is used; the rows
	// above live in the dropped tables, so the schema must match 0003.
	if err := store.MigrateDown(ctx, db.Pool, 3); err != nil {
		t.Fatal(err)
	}
	sameShape(t, "after down", before, schemaShape(t, db))
	var blobs int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM blobs WHERE level = 1`).Scan(&blobs); err != nil || blobs != 2 {
		t.Fatalf("blobs after down = %d, %v", blobs, err)
	}

	if v, err := store.Migrate(ctx, db.Pool, nil); err != nil || v != 4 {
		t.Fatalf("up again = %d, %v", v, err)
	}
	sameShape(t, "after up again", up, schemaShape(t, db))
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM levels_used WHERE level = 1`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("levels_used after up again = %d, %v", n, err)
	}
}
