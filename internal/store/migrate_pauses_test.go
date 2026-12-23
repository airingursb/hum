package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// TestMigrate0008UpDownUp: 0008 applies on the schema of every migration
// before it (up to 7: 0006 and 0007 may land first, #203 and #207), only adds
// write_pauses, keeps one row per subject, its Down puts the schema back
// exactly as it was, and it applies again after that.
func TestMigrate0008UpDownUp(t *testing.T) {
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

	if err := store.MigrateUpTo(ctx, db.Pool, 7); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	if hasLine(before, "table write_pauses ") {
		t.Fatal("write_pauses exists before 0008")
	}
	mustExec(`INSERT INTO access_keys (key_id, secret_sha256, principal, author_name, author_email, kind, paths, ops, issued_by, agent_session, created_at)
	          VALUES ('k_1', '\x01'::bytea, 'user:a', 'A', 'a@example.com', 3, '{/}', '{read,write}', 'user:a', 's_1', now())`)

	if err := store.MigrateUpTo(ctx, db.Pool, 8); err != nil {
		t.Fatalf("up to 8: %v", err)
	}
	up := schemaShape(t, db)
	for _, want := range []string{
		"table write_pauses -- Write pauses after repeated rate limits",
		"column write_pauses.subject text NOT NULL -- session:<principal>/<agent_session>",
		"column write_pauses.key_id text NOT NULL -- The key whose request tipped",
		"column write_pauses.reason text NOT NULL -- Why it was paused",
		"column write_pauses.paused_at timestamp with time zone NOT NULL -- ",
		"column write_pauses.resumed_at timestamp with time zone -- ",
		"column write_pauses.resumed_by text -- ",
		"constraint write_pauses.write_pauses_pkey PRIMARY KEY (subject)",
	} {
		if !hasLine(up, want) {
			t.Errorf("after up: no line starting with %q", want)
		}
	}
	// Up only adds, and only to write_pauses.
	onlyBefore, onlyUp := shapeDiff(before, up)
	if len(onlyBefore) > 0 {
		t.Errorf("0008 Up removed or changed:\n  %s", strings.Join(onlyBefore, "\n  "))
	}
	for _, l := range onlyUp {
		if !strings.Contains(l, "write_pauses") {
			t.Errorf("0008 Up added outside write_pauses: %s", l)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	// One row per subject: pausing again after a resume overwrites the row.
	const subject = "session:user:a/s_1"
	mustExec(`INSERT INTO write_pauses (subject, key_id, reason, paused_at) VALUES ($1, 'k_1', 'rate_limited', now() - interval '2 hours')`, subject)
	if err := exec(`INSERT INTO write_pauses (subject, key_id, reason, paused_at) VALUES ($1, 'k_2', 'rate_limited', now())`, subject); err == nil {
		t.Error("a second row for the same subject was accepted")
	}
	mustExec(`UPDATE write_pauses SET resumed_at = now() - interval '1 hour', resumed_by = 'user:a' WHERE subject = $1`, subject)
	mustExec(`INSERT INTO write_pauses (subject, key_id, reason, paused_at) VALUES ($1, 'k_2', 'rate_limited', now())
	          ON CONFLICT (subject) DO UPDATE SET key_id = excluded.key_id, reason = excluded.reason,
	            paused_at = excluded.paused_at, resumed_at = NULL, resumed_by = NULL`, subject)
	var key string
	var paused bool
	if err := db.Pool.QueryRow(ctx, `SELECT key_id, resumed_at IS NULL FROM write_pauses WHERE subject = $1`, subject).Scan(&key, &paused); err != nil ||
		key != "k_2" || !paused {
		t.Fatalf("after pausing again: key %q paused %v, %v", key, paused, err)
	}
	mustExec(`INSERT INTO write_pauses (subject, key_id, reason, paused_at) VALUES ('key:k_3', 'k_3', 'rate_limited', now())`)

	for _, bad := range []struct{ what, sql string }{
		{"a subject of another kind", `INSERT INTO write_pauses (subject, key_id, reason, paused_at) VALUES ('principal:user:a', 'k_1', 'rate_limited', now())`},
		{"a session subject without a session", `INSERT INTO write_pauses (subject, key_id, reason, paused_at) VALUES ('session:user:a', 'k_1', 'rate_limited', now())`},
		{"an empty reason", `INSERT INTO write_pauses (subject, key_id, reason, paused_at) VALUES ('key:k_4', 'k_4', '', now())`},
		{"resumed_at without resumed_by", `UPDATE write_pauses SET resumed_at = now() WHERE subject = 'key:k_3'`},
		{"resumed_by without resumed_at", `UPDATE write_pauses SET resumed_by = 'user:a' WHERE subject = 'key:k_3'`},
		{"resumed before paused", `UPDATE write_pauses SET resumed_at = paused_at - interval '1 second', resumed_by = 'user:a' WHERE subject = 'key:k_3'`},
	} {
		if err := exec(bad.sql); err == nil || !strings.Contains(err.Error(), "violates check constraint") {
			t.Errorf("%s: %v; want a check constraint violation", bad.what, err)
		}
	}

	// Down drops the table with its rows and leaves the schema as before.
	if err := store.MigrateDown(ctx, db.Pool, 7); err != nil {
		t.Fatal(err)
	}
	sameShape(t, "after down", before, schemaShape(t, db))
	var keys int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM access_keys`).Scan(&keys); err != nil || keys != 1 {
		t.Fatalf("access_keys after down = %d, %v", keys, err)
	}

	if err := store.MigrateUpTo(ctx, db.Pool, 8); err != nil {
		t.Fatalf("up again: %v", err)
	}
	sameShape(t, "after up again", up, schemaShape(t, db))
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM write_pauses`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("write_pauses after up again = %d, %v", n, err)
	}
}
