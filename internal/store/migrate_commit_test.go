package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// TestMigrate0005UpDownUp: 0005 applies on a schema at 0004 that already has
// drafts, allows one temporary draft per commit scope (normal drafts and
// NULL scopes are not limited), and its Down puts the schema back exactly as
// 0004 left it.
func TestMigrate0005UpDownUp(t *testing.T) {
	ctx := context.Background()
	db := pgtest.NewEmpty(t)
	exec := func(sql string, args ...any) error {
		_, err := db.Pool.Exec(ctx, sql, args...)
		return err
	}
	draft := func(id string, kind int, scope any) error {
		return exec(`INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, state, owner, key_id, kind, commit_scope,
		    last_active_at, expires_at, created_at, updated_at)
		  VALUES ($1, 1, 0, 1, 1, 'app:kb', 'k_1', $2, $3::bytea, now(), now(), now(), now())`, id, kind, scope)
	}

	if err := store.MigrateUpTo(ctx, db.Pool, 4); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	if hasLine(before, "column drafts.commit_scope ") {
		t.Fatal("drafts.commit_scope exists before 0005")
	}
	if err := exec(`INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, state, owner, key_id, last_active_at, expires_at, created_at, updated_at)
	  VALUES ('d_old', 1, 0, 1, 1, 'user:a', 'k_1', now(), now(), now(), now())`); err != nil {
		t.Fatal(err)
	}

	if err := store.MigrateUpTo(ctx, db.Pool, 5); err != nil {
		t.Fatal(err)
	}
	up := schemaShape(t, db)
	for _, want := range []string{
		"column drafts.commit_scope bytea -- idempotency_keys.scope_hash of the POST /commit request",
		"column drafts.commit_request bytea -- sha256 of the canonical POST /commit request",
		"column drafts.kind smallint NOT NULL DEFAULT 1 -- 1 normal, 2 temporary draft opened by POST /commit",
		"index drafts_commit_scope CREATE UNIQUE INDEX drafts_commit_scope ON " + db.Schema + ".drafts USING btree (commit_scope) WHERE (kind = 2)",
	} {
		if !hasLine(up, want) {
			t.Errorf("missing after up: %s", want)
		}
	}
	// Only drafts.kind's comment and the new columns and index differ.
	onlyBefore, onlyUp := shapeDiff(before, up)
	if len(onlyBefore) != 1 || !strings.HasPrefix(onlyBefore[0], "column drafts.kind ") || len(onlyUp) != 4 {
		t.Fatalf("0005 changed more than it should:\nremoved:\n  %s\nadded:\n  %s", strings.Join(onlyBefore, "\n  "), strings.Join(onlyUp, "\n  "))
	}
	var scope []byte
	if err := db.Pool.QueryRow(ctx, `SELECT commit_scope FROM drafts WHERE draft_id = 'd_old'`).Scan(&scope); err != nil || scope != nil {
		t.Fatalf("existing draft commit_scope = %x, %v; want NULL", scope, err)
	}

	if err := draft("d_c1", 2, `\x01`); err != nil {
		t.Fatal(err)
	}
	if err := draft("d_c2", 2, `\x01`); err == nil || !strings.Contains(err.Error(), "drafts_commit_scope") {
		t.Fatalf("second temporary draft for one scope: %v; want a unique violation", err)
	}
	for _, ok := range []struct {
		id    string
		kind  int
		scope any
	}{{"d_c3", 2, `\x02`}, {"d_c4", 2, nil}, {"d_c5", 2, nil}, {"d_n1", 1, `\x01`}} {
		if err := draft(ok.id, ok.kind, ok.scope); err != nil {
			t.Errorf("%s: %v", ok.id, err)
		}
	}

	if err := store.MigrateDown(ctx, db.Pool, 4); err != nil {
		t.Fatal(err)
	}
	sameShape(t, "after down", before, schemaShape(t, db))
	if err := store.MigrateUpTo(ctx, db.Pool, 5); err != nil {
		t.Fatal(err)
	}
	sameShape(t, "after up again", up, schemaShape(t, db))
}
