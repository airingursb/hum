package store_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// TestMigrate0007UpDownUp: 0007 adds drafts.commit_scope, unique among
// temporary drafts (kind = 2), and drafts.commit_request, both refused on
// normal ones and set only together; its Down puts the schema back exactly as 0006 left it and
// keeps the drafts.
func TestMigrate0007UpDownUp(t *testing.T) {
	ctx := context.Background()
	db := pgtest.NewEmpty(t)
	exec := func(sql string, args ...any) error {
		t.Helper()
		_, err := db.Pool.Exec(ctx, sql, args...)
		return err
	}
	draft := func(id string, kind int, scope []byte, req ...byte) error {
		var r []byte
		if len(req) > 0 {
			r = req
		}
		return exec(`INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, state, owner, key_id, kind, commit_scope, commit_request,
		    last_active_at, expires_at, created_at, updated_at)
		  VALUES ($1, 1, 0, 1, 1, 'app:bot', 'k_x', $2, $3, $4, now(), now(), now(), now())`, id, kind, scope, r)
	}

	if err := store.MigrateUpTo(ctx, db.Pool, 6); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	if err := store.MigrateUpTo(ctx, db.Pool, 7); err != nil {
		t.Fatal(err)
	}

	if err := draft("d_a", 2, []byte{1}, 9); err != nil {
		t.Fatal(err)
	}
	if err := draft("d_b", 2, []byte{1}, 10); err == nil || !strings.Contains(err.Error(), `"drafts_commit_scope"`) {
		t.Fatalf("second temporary draft with the same scope: %v", err)
	}
	if err := draft("d_c", 1, []byte{2}); err == nil || !strings.Contains(err.Error(), "drafts_commit_scope_kind") {
		t.Fatalf("normal draft with a commit_scope: %v", err)
	}
	if err := draft("d_g", 1, nil, 3); err == nil || !strings.Contains(err.Error(), "drafts_commit_scope_kind") {
		t.Fatalf("normal draft with a commit_request: %v", err)
	}
	if err := draft("d_d", 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := draft("d_e", 2, nil, 4); err == nil || !strings.Contains(err.Error(), "drafts_commit_scope_kind") {
		t.Fatalf("commit_request without a commit_scope: %v", err)
	}
	if err := draft("d_h", 2, []byte{5}); err == nil || !strings.Contains(err.Error(), "drafts_commit_scope_kind") {
		t.Fatalf("commit_scope without a commit_request: %v", err)
	}
	if err := draft("d_f", 2, nil); err != nil {
		t.Fatal(err)
	}

	if err := store.MigrateDown(ctx, db.Pool, 6); err != nil {
		t.Fatal(err)
	}
	if after := schemaShape(t, db); !slices.Equal(after, before) {
		t.Fatalf("schema after down differs from 0006:\n%s\nvs\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM drafts WHERE kind = 2`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("temporary drafts after down = %d, %v", n, err)
	}
	if err := store.MigrateUpTo(ctx, db.Pool, 7); err != nil {
		t.Fatal(err)
	}
}
