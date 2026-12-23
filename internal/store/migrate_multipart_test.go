package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// TestMigrate0007UpDownUp: 0007 adds the three multipart columns of uploads
// with their checks, its Down puts the schema back exactly as before (also
// the comments it changed), refuses while a multipart upload is in flight,
// and it applies again after that. It starts from every migration below 0007
// (up to 6), so it holds whether or not #203's 0006 is in.
func TestMigrate0007UpDownUp(t *testing.T) {
	ctx := context.Background()
	db := pgtest.NewEmpty(t)
	exec := func(sql string) error {
		t.Helper()
		_, err := db.Pool.Exec(ctx, sql)
		return err
	}

	if err := store.MigrateUpTo(ctx, db.Pool, 6); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	if err := store.MigrateUpTo(ctx, db.Pool, 7); err != nil {
		t.Fatal(err)
	}
	up := schemaShape(t, db)
	for _, want := range []string{"column uploads.part_size bigint", "column uploads.verified_at timestamp with time zone", "column uploads.void_reason text"} {
		if !hasLine(up, want) {
			t.Errorf("after up: no line starting %q", want)
		}
	}

	row := func(state int, extra string) string {
		return `INSERT INTO uploads (upload_id, draft_id, key_id, sha256, size, state, staging_key, created_at, expires_at` + extra +
			`) VALUES ('u_` + strings.Repeat("A", 25) + string(rune('0'+state)) + `', 'd_1', 'k_1', '\x01', 200000000, ` +
			string(rune('0'+state)) + `, 'staging/l1/d_1/u_1', now(), now()`
	}
	if err := exec(row(1, ", part_size") + `, 0)`); err == nil {
		t.Error("part_size 0 accepted")
	}
	if err := exec(row(5, ", void_reason") + `, 'lost')`); err == nil {
		t.Error("unknown void_reason accepted")
	}
	if err := exec(row(1, ", part_size") + `, 16777216)`); err != nil {
		t.Fatal(err)
	}
	if err := store.MigrateDown(ctx, db.Pool, 6); err == nil || !strings.Contains(err.Error(), "0007 down refused") {
		t.Fatalf("down with an upload in flight = %v; want refused", err)
	}
	sameShape(t, "after refused down", up, schemaShape(t, db))

	if err := exec(`UPDATE uploads SET state = 5, void_reason = 'aborted'`); err != nil {
		t.Fatal(err)
	}
	if err := store.MigrateDown(ctx, db.Pool, 6); err != nil {
		t.Fatal(err)
	}
	sameShape(t, "after down", before, schemaShape(t, db))
	if err := store.MigrateUpTo(ctx, db.Pool, 7); err != nil {
		t.Fatal(err)
	}
	sameShape(t, "after up again", up, schemaShape(t, db))
}
