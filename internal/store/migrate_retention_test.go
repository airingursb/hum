package store_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// schemaShape lists every table, column, index and constraint of the test
// schema with its comment, one line each, sorted. Column positions are left
// out: a column dropped and added again gets a new attnum but is the same
// column.
func schemaShape(t *testing.T, db *pgtest.DB) []string {
	t.Helper()
	rows, err := db.Pool.Query(context.Background(), `
	  SELECT 'table ' || c.relname || ' -- ' || COALESCE(obj_description(c.oid, 'pg_class'), '')
	    FROM pg_class c WHERE c.relnamespace = $1::text::regnamespace AND c.relkind = 'r'
	  UNION ALL
	  SELECT 'column ' || c.relname || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod)
	         || CASE WHEN a.attnotnull THEN ' NOT NULL' ELSE '' END
	         || COALESCE(' DEFAULT ' || pg_get_expr(d.adbin, d.adrelid), '')
	         || CASE WHEN a.attidentity <> ''::"char" THEN ' IDENTITY ' || a.attidentity::text ELSE '' END
	         || ' -- ' || COALESCE(col_description(c.oid, a.attnum), '')
	    FROM pg_class c
	    JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
	    LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
	   WHERE c.relnamespace = $1::text::regnamespace AND c.relkind = 'r'
	  UNION ALL
	  SELECT 'index ' || indexname || ' ' || indexdef FROM pg_indexes WHERE schemaname = $1::text
	  UNION ALL
	  SELECT 'constraint ' || cl.relname || '.' || co.conname || ' ' || pg_get_constraintdef(co.oid)
	    FROM pg_constraint co JOIN pg_class cl ON cl.oid = co.conrelid
	   WHERE co.connamespace = $1::text::regnamespace`, db.Schema)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// shapeDiff returns the lines only in a and only in b.
func shapeDiff(a, b []string) (onlyA, onlyB []string) {
	for _, l := range a {
		if _, ok := slices.BinarySearch(b, l); !ok {
			onlyA = append(onlyA, l)
		}
	}
	for _, l := range b {
		if _, ok := slices.BinarySearch(a, l); !ok {
			onlyB = append(onlyB, l)
		}
	}
	return onlyA, onlyB
}

func sameShape(t *testing.T, what string, want, got []string) {
	t.Helper()
	if onlyWant, onlyGot := shapeDiff(want, got); len(onlyWant)+len(onlyGot) > 0 {
		t.Fatalf("%s: schema differs\nmissing:\n  %s\nextra:\n  %s", what,
			strings.Join(onlyWant, "\n  "), strings.Join(onlyGot, "\n  "))
	}
}

func hasLine(shape []string, prefix string) bool {
	return slices.ContainsFunc(shape, func(l string) bool { return strings.HasPrefix(l, prefix) })
}

// TestMigrate0003UpDownUp: 0003 applies on a v0.1 schema that already has
// rows, its Down puts the schema back exactly as 0002 left it, and it
// applies again after that.
func TestMigrate0003UpDownUp(t *testing.T) {
	ctx := context.Background()
	db := pgtest.NewEmpty(t)

	if err := store.MigrateUpTo(ctx, db.Pool, 2); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	if hasLine(before, "table retention_queue ") {
		t.Fatal("retention_queue exists before 0003")
	}
	// Rows a v0.1 deployment may have: a repo and (in theory; v0.1 never
	// writes it) a progress row. The new NOT NULL column must fill in.
	if _, err := db.Pool.Exec(ctx, `INSERT INTO repos (repo_id, prefix, name, mode, created_at) VALUES (1, '/kb/', 'kb', 1, now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO retention_progress (repo_id, last_seq) VALUES (1, 42)`); err != nil {
		t.Fatal(err)
	}

	v, err := store.Migrate(ctx, db.Pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v != 3 {
		t.Fatalf("version after up = %d, want 3", v)
	}
	up := schemaShape(t, db)
	for _, want := range []string{
		"table retention_queue -- Prune job work list",
		"column retention_queue.repo_id smallint NOT NULL -- References repos.repo_id.",
		"column retention_queue.path_id bigint NOT NULL -- References paths.path_id",
		"column retention_queue.due_at timestamp with time zone NOT NULL -- ",
		"column retention_queue.reason smallint NOT NULL -- 1 changed",
		"constraint retention_queue.retention_queue_pkey PRIMARY KEY (repo_id, path_id)",
		"index retention_queue_due CREATE INDEX retention_queue_due ON " + db.Schema + ".retention_queue USING btree (repo_id, due_at)",
		"column retention_progress.swept_rule_set_seq bigint NOT NULL DEFAULT 0 -- Newest",
		"column retention_progress.sweep_target_seq bigint -- Rule set",
		"column retention_progress.sweep_after_id bigint -- Cursor",
		"column repos.retention_hold_until timestamp with time zone -- Prune and reclaim skip",
		"column repos.retention_hold_reason text -- Why",
	} {
		if !hasLine(up, want) {
			t.Errorf("after up: no line starting with %q", want)
		}
	}
	// The sweep cursor is a path_id (#132): no text cursor whose compare
	// depends on a collation.
	if hasLine(up, "column retention_progress.sweep_after ") {
		t.Error("after up: text cursor retention_progress.sweep_after still exists")
	}
	if onlyBefore, _ := shapeDiff(before, up); len(onlyBefore) > 0 {
		t.Errorf("0003 Up removed or changed:\n  %s", strings.Join(onlyBefore, "\n  "))
	}
	if t.Failed() {
		t.FailNow()
	}
	var swept int64
	var target *int64
	var holdUntil *string
	if err := db.Pool.QueryRow(ctx, `SELECT p.swept_rule_set_seq, p.sweep_target_seq, r.retention_hold_until::text
	    FROM retention_progress p JOIN repos r USING (repo_id) WHERE repo_id = 1`).Scan(&swept, &target, &holdUntil); err != nil {
		t.Fatal(err)
	}
	if swept != 0 || target != nil || holdUntil != nil {
		t.Fatalf("existing rows after up: swept=%d target=%v hold=%v, want 0, NULL, NULL", swept, target, holdUntil)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO retention_queue (repo_id, path_id, due_at, reason) VALUES (1, 7, now(), 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO retention_queue (repo_id, path_id, due_at, reason) VALUES (1, 7, now(), 2)`); err == nil {
		t.Fatal("second queue row for the same (repo_id, path_id) was accepted")
	}

	if err := store.MigrateDown(ctx, db.Pool, 2); err != nil {
		t.Fatal(err)
	}
	down := schemaShape(t, db)
	sameShape(t, "after down", before, down)
	// Spelled out (sameShape already implies it): the cursor column is gone
	// and a statement using it fails.
	if hasLine(down, "column retention_progress.sweep_after_id ") {
		t.Fatal("after down: retention_progress.sweep_after_id still exists")
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE retention_progress SET sweep_after_id = 1`); err == nil {
		t.Fatal("after down: UPDATE of sweep_after_id succeeded")
	}
	var lastSeq int64
	if err := db.Pool.QueryRow(ctx, `SELECT last_seq FROM retention_progress WHERE repo_id = 1`).Scan(&lastSeq); err != nil || lastSeq != 42 {
		t.Fatalf("progress row after down: last_seq=%d, %v", lastSeq, err)
	}

	if v, err := store.Migrate(ctx, db.Pool, nil); err != nil || v != 3 {
		t.Fatalf("up again = %d, %v", v, err)
	}
	sameShape(t, "after up again", up, schemaShape(t, db))
	// The cursor column is back, NULL for the surviving row, and writable.
	var cursor *int64
	if err := db.Pool.QueryRow(ctx, `SELECT sweep_after_id FROM retention_progress WHERE repo_id = 1`).Scan(&cursor); err != nil || cursor != nil {
		t.Fatalf("after up again: sweep_after_id = %v, %v, want NULL", cursor, err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE retention_progress SET sweep_after_id = 7 WHERE repo_id = 1`); err != nil {
		t.Fatalf("after up again: write sweep_after_id: %v", err)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT sweep_after_id FROM retention_progress WHERE repo_id = 1`).Scan(&cursor); err != nil || cursor == nil || *cursor != 7 {
		t.Fatalf("after up again: sweep_after_id = %v, %v", cursor, err)
	}
}
