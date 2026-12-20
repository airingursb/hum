package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// TestMigrate0005UpDownUp: 0005 adds pointers and attestations with the
// constraints D44 relies on, its Down refuses while either table has rows,
// and once both are empty Down puts the schema back exactly as 0004 left it.
func TestMigrate0005UpDownUp(t *testing.T) {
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

	if err := store.MigrateUpTo(ctx, db.Pool, 4); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	for _, tbl := range []string{"pointers", "attestations"} {
		if hasLine(before, "table "+tbl+" ") {
			t.Fatalf("%s exists before 0005", tbl)
		}
	}
	if v, err := store.Migrate(ctx, db.Pool, nil); err != nil || v != 5 {
		t.Fatalf("up = %d, %v; want 5", v, err)
	}
	up := schemaShape(t, db)
	for _, want := range []string{
		"table pointers -- Named pointers",
		"constraint pointers.pointers_pkey PRIMARY KEY (name)",
		"index pointers_target CREATE INDEX pointers_target ON",
		"table attestations -- Verification evidence",
		"constraint attestations.attestations_pkey PRIMARY KEY (attestation_id)",
		"index att_draft CREATE INDEX att_draft ON",
		"index att_ref CREATE INDEX att_ref ON",
	} {
		if !hasLine(up, want) {
			t.Errorf("after up: no line starting %q", want)
		}
	}
	if t.Failed() {
		t.Logf("schema:\n%s", strings.Join(up, "\n"))
	}

	// No seeded green line: main-green does not exist until the job moves it.
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pointers`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("pointers rows after up = %d, %v; want 0", n, err)
	}

	mustExec(`INSERT INTO pointers (name, kind, ref_id, seq, moved_by, reason, moved_at)
	          VALUES ('main-green', 1, 1, 7, 'app:humd', '{"attestations":["at_1"]}', now())`)
	mustExec(`INSERT INTO attestations (attestation_id, subject_kind, draft_id, draft_rev, ref_id, base_seq,
	          check_name, watch_prefixes, status, reporter, key_id, self_reported, created_at)
	          VALUES ('at_1', 1, 'd_1', 2, 1, 7, 'ci:unit', '{/hum/}', 1, 'app:ci', 'k_1', false, now())`)
	mustExec(`INSERT INTO attestations (attestation_id, subject_kind, ref_id, base_seq,
	          check_name, watch_prefixes, status, view_hash, reporter, key_id, self_reported, created_at)
	          VALUES ('at_2', 2, 1, 7, 'ci:unit', '{/hum/}', 2, $1, 'app:ci', 'k_1', false, now())`, make([]byte, 32))

	for _, bad := range []struct{ what, sql string }{
		{"green kind with another name", `INSERT INTO pointers (name, kind, ref_id, seq, moved_by, moved_at) VALUES ('green2', 1, 1, 1, 'app:humd', now())`},
		{"tag without tag/ prefix", `INSERT INTO pointers (name, kind, ref_id, seq, moved_by, moved_at) VALUES ('v1', 2, 1, 1, 'user:a', now())`},
		{"unknown pointer kind", `INSERT INTO pointers (name, kind, ref_id, seq, moved_by, moved_at) VALUES ('tag/x', 3, 1, 1, 'user:a', now())`},
		{"pointer at seq 0", `INSERT INTO pointers (name, kind, ref_id, seq, moved_by, moved_at) VALUES ('tag/x', 2, 1, 0, 'user:a', now())`},
		{"draft evidence without draft", `INSERT INTO attestations (attestation_id, subject_kind, ref_id, base_seq, check_name, watch_prefixes, status, reporter, key_id, self_reported, created_at)
		  VALUES ('at_x', 1, 1, 7, 'c', '{/hum/}', 1, 'app:ci', 'k_1', false, now())`},
		{"main evidence with a draft", `INSERT INTO attestations (attestation_id, subject_kind, draft_id, draft_rev, ref_id, base_seq, check_name, watch_prefixes, status, reporter, key_id, self_reported, created_at)
		  VALUES ('at_x', 2, 'd_1', 1, 1, 7, 'c', '{/hum/}', 1, 'app:ci', 'k_1', false, now())`},
		{"draft without rev", `INSERT INTO attestations (attestation_id, subject_kind, draft_id, ref_id, base_seq, check_name, watch_prefixes, status, reporter, key_id, self_reported, created_at)
		  VALUES ('at_x', 1, 'd_1', 1, 7, 'c', '{/hum/}', 1, 'app:ci', 'k_1', false, now())`},
		{"rev 0", `INSERT INTO attestations (attestation_id, subject_kind, draft_id, draft_rev, ref_id, base_seq, check_name, watch_prefixes, status, reporter, key_id, self_reported, created_at)
		  VALUES ('at_x', 1, 'd_1', 0, 1, 7, 'c', '{/hum/}', 1, 'app:ci', 'k_1', false, now())`},
		{"unknown status", `INSERT INTO attestations (attestation_id, subject_kind, ref_id, base_seq, check_name, watch_prefixes, status, reporter, key_id, self_reported, created_at)
		  VALUES ('at_x', 2, 1, 7, 'c', '{/hum/}', 5, 'app:ci', 'k_1', false, now())`},
		{"unknown subject", `INSERT INTO attestations (attestation_id, subject_kind, ref_id, base_seq, check_name, watch_prefixes, status, reporter, key_id, self_reported, created_at)
		  VALUES ('at_x', 4, 1, 7, 'c', '{/hum/}', 1, 'app:ci', 'k_1', false, now())`},
		{"empty check name", `INSERT INTO attestations (attestation_id, subject_kind, ref_id, base_seq, check_name, watch_prefixes, status, reporter, key_id, self_reported, created_at)
		  VALUES ('at_x', 2, 1, 7, '', '{/hum/}', 1, 'app:ci', 'k_1', false, now())`},
		{"no watch prefixes", `INSERT INTO attestations (attestation_id, subject_kind, ref_id, base_seq, check_name, watch_prefixes, status, reporter, key_id, self_reported, created_at)
		  VALUES ('at_x', 2, 1, 7, 'c', '{}', 1, 'app:ci', 'k_1', false, now())`},
		{"short view hash", `INSERT INTO attestations (attestation_id, subject_kind, ref_id, base_seq, check_name, watch_prefixes, status, view_hash, reporter, key_id, self_reported, created_at)
		  VALUES ('at_x', 2, 1, 7, 'c', '{/hum/}', 1, '\x01'::bytea, 'app:ci', 'k_1', false, now())`},
	} {
		if err := exec(bad.sql); err == nil || !strings.Contains(err.Error(), "violates check constraint") {
			t.Errorf("%s: %v; want a check constraint violation", bad.what, err)
		}
	}

	// Down refuses while either table has rows, and leaves the schema at 0005.
	for _, tbl := range []string{"attestations", "pointers"} {
		if err := store.MigrateDown(ctx, db.Pool, 4); err == nil || !strings.Contains(err.Error(), "0005 down refused") {
			t.Fatalf("down with %s rows: %v; want refused", tbl, err)
		}
		sameShape(t, "after refused down", up, schemaShape(t, db))
		mustExec(`DELETE FROM ` + tbl)
	}

	if err := store.MigrateDown(ctx, db.Pool, 4); err != nil {
		t.Fatal(err)
	}
	sameShape(t, "after down", before, schemaShape(t, db))

	if v, err := store.Migrate(ctx, db.Pool, nil); err != nil || v != 5 {
		t.Fatalf("up again = %d, %v", v, err)
	}
	sameShape(t, "after up again", up, schemaShape(t, db))
}
