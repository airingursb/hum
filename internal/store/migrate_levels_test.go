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
		"column policy_rules.agent_read smallint NOT NULL DEFAULT 0 -- Session keys only (13.3): 0 inherit",
		"column policy_rules.agent_labels jsonb -- ",
		"constraint policy_rules.policy_rules_pkey PRIMARY KEY (repo_id, source_seq, ord)",
		"table policy_head -- Single row",
		"column policy_head.one boolean NOT NULL DEFAULT true -- ",
		"column policy_head.version bigint NOT NULL -- main seq",
		"table levels_used -- Level ids",
		"constraint levels_used.levels_used_pkey PRIMARY KEY (level)",
		"table reclassify_jobs -- Backfill after a level change",
		"column reclassify_jobs.state smallint NOT NULL -- 1 pending",
		"column reclassify_jobs.cursor_path bigint NOT NULL DEFAULT 0 -- Resume point of phase 1",
		"column reclassify_jobs.cursor_text text -- Resume point of phase 2",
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
	// A rule without agent_read is stored as 0 (inherit), not 1 (allow):
	// otherwise reloading the rules lifts the parent's deny.
	var agentRead int16
	if err := db.Pool.QueryRow(ctx, `SELECT agent_read FROM policy_rules WHERE ord = 1`).Scan(&agentRead); err != nil || agentRead != 0 {
		t.Fatalf("default agent_read = %d, %v; want 0 (inherit)", agentRead, err)
	}
	mustExec(`INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, level, agent_read) VALUES (1, 5, 3, '/kb/meetings/minutes/', 2, 0)`)
	for _, v := range []int{1, 3} {
		mustExec(`INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, agent_read) VALUES (1, 5, $1, '/kb/y/', $2)`, 10+v, v)
	}
	if err := exec(`INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, agent_read) VALUES (1, 5, 2, '/kb/x/', 2)`); err == nil {
		t.Error("agent_read = 2 without agent_labels was accepted")
	}
	for _, v := range []int{4, -1} {
		if err := exec(`INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, agent_read) VALUES (1, 5, 2, '/kb/x/', $1)`, v); err == nil {
			t.Errorf("agent_read = %d was accepted", v)
		}
	}
	mustExec(`INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, created_at)
	          VALUES ('j_1', '/kb/meetings/', 1, 2, 5, 1, now())`)
	var phase int16
	var cursor, copied, skipped int64
	var cursorText *string
	if err := db.Pool.QueryRow(ctx, `SELECT phase, cursor_path, cursor_text, copied, skipped FROM reclassify_jobs WHERE job_id = 'j_1'`).
		Scan(&phase, &cursor, &cursorText, &copied, &skipped); err != nil {
		t.Fatal(err)
	}
	if phase != 1 || cursor != 0 || cursorText != nil || copied != 0 || skipped != 0 {
		t.Fatalf("new job defaults: phase %d cursor %d cursor_text %v copied %d skipped %d", phase, cursor, cursorText, copied, skipped)
	}
	// Phase 2 resumes from a text id (draft_id/upload_id), which cursor_path
	// cannot hold.
	const uploadID = "u_01JF0000000000000000000000"
	mustExec(`UPDATE reclassify_jobs SET phase = 2, cursor_text = $1 WHERE job_id = 'j_1'`, uploadID)
	if err := db.Pool.QueryRow(ctx, `SELECT cursor_text FROM reclassify_jobs WHERE job_id = 'j_1'`).Scan(&cursorText); err != nil ||
		cursorText == nil || *cursorText != uploadID {
		t.Fatalf("cursor_text after update = %v, %v", cursorText, err)
	}
	for _, bad := range []struct{ what, sql string }{
		{"a relative policy prefix", `INSERT INTO policy_rules (repo_id, source_seq, ord, prefix) VALUES (1, 5, 2, 'kb/x/')`},
		{"a policy prefix without a trailing slash", `INSERT INTO policy_rules (repo_id, source_seq, ord, prefix) VALUES (1, 5, 2, '/kb/x')`},
		{"a negative rule level", `INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, level) VALUES (1, 5, 2, '/kb/x/', -1)`},
		{"a negative default level", `INSERT INTO policy_sets (repo_id, source_seq, default_level, rule_count, created_at) VALUES (1, 6, -1, 0, now())`},
		{"a negative used level", `INSERT INTO levels_used (level, first_used) VALUES (-1, now())`},
		{"a negative export level", `UPDATE repos SET export_max_level = -1 WHERE repo_id = 1`},
		{"job state 6", `INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, created_at) VALUES ('j_2', '/kb/a/', 1, 2, 5, 6, now())`},
		{"job state 0", `INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, created_at) VALUES ('j_2', '/kb/a/', 1, 2, 5, 0, now())`},
		{"job phase 3", `INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, phase, created_at) VALUES ('j_2', '/kb/a/', 1, 2, 5, 1, 3, now())`},
		{"a negative job level", `INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, created_at) VALUES ('j_2', '/kb/a/', -1, 2, 5, 1, now())`},
		{"a job prefix without a trailing slash", `INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, created_at) VALUES ('j_2', '/kb/a', 1, 2, 5, 1, now())`},
	} {
		if err := exec(bad.sql); err == nil || !strings.Contains(err.Error(), "violates check constraint") {
			t.Errorf("%s: %v; want a check constraint violation", bad.what, err)
		}
	}
	mustExec(`UPDATE repos SET export_max_level = 0 WHERE repo_id = 1`)
	mustExec(`UPDATE repos SET export_max_level = NULL WHERE repo_id = 1`)

	// Down refuses while a compiled policy rule exists.
	if err := store.MigrateDown(ctx, db.Pool, 3); err == nil || !strings.Contains(err.Error(), "0004 down refused") {
		t.Fatalf("down with policy_rules rows: %v; want refused", err)
	}
	if !hasLine(schemaShape(t, db), "table policy_rules ") {
		t.Fatal("refused down dropped policy_rules")
	}
	mustExec(`DELETE FROM policy_rules`)

	// With every level at 1 and no rules, Down goes through; the remaining
	// rows live in the dropped tables, so the schema must match 0003.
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

// TestMigrate0004DownRefusedWhenLevelsUsed: once content or a key sits at a
// level other than 1, 0004 Down fails and leaves the schema at 0004, because
// code before 0004 would let every key whose paths cover a restricted path
// read it.
func TestMigrate0004DownRefusedWhenLevelsUsed(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ name, sql string }{
		{"blob at level 2", `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
		                     VALUES ('\x03'::bytea, 2, 3, 3, 0, '\x00'::bytea, true, now())`},
		{"blob at level 0", `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
		                     VALUES ('\x03'::bytea, 0, 3, 3, 0, '\x00'::bytea, true, now())`},
		{"key at level 2", `INSERT INTO access_keys (key_id, secret_sha256, principal, author_name, author_email, kind, paths, ops, issued_by, max_level, created_at)
		                    VALUES ('k_1', '\x01'::bytea, 'user:a', 'A', 'a@example.com', 1, '{/}', '{read}', 'user:a', 2, now())`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := pgtest.NewEmpty(t)
			if v, err := store.Migrate(ctx, db.Pool, nil); err != nil || v != 4 {
				t.Fatalf("up = %d, %v; want 4", v, err)
			}
			if _, err := db.Pool.Exec(ctx, tc.sql); err != nil {
				t.Fatal(err)
			}
			up := schemaShape(t, db)
			err := store.MigrateDown(ctx, db.Pool, 3)
			if err == nil || !strings.Contains(err.Error(), "0004 down refused") {
				t.Fatalf("down = %v; want refused", err)
			}
			sameShape(t, "after refused down", up, schemaShape(t, db))
			if v, err := store.Migrate(ctx, db.Pool, nil); err != nil || v != 4 {
				t.Fatalf("version after refused down = %d, %v; want 4", v, err)
			}
		})
	}
}
