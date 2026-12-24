package store_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// purgesVersion is the migration that adds the purges table.
const purgesVersion = 6

// The purges migration adds that table only (13.9): up, down to the version
// before gives back its schema, up again works.
func TestMigratePurgesUpDownUp(t *testing.T) {
	ctx := context.Background()
	db := pgtest.NewEmpty(t)
	if err := store.MigrateUpTo(ctx, db.Pool, purgesVersion-1); err != nil {
		t.Fatal(err)
	}
	before := schemaShape(t, db)
	if err := store.MigrateUpTo(ctx, db.Pool, purgesVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO purges (sha256, audit_id, purged_at, principal, reason, size, git_sha1, state)
	  VALUES ('\x01', 1, now(), 'user:a', 'r', 1, '\x02', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := store.MigrateDown(ctx, db.Pool, purgesVersion-1); err != nil {
		t.Fatal(err)
	}
	if after := schemaShape(t, db); !slices.Equal(after, before) {
		t.Fatalf("schema after down differs from the one before:\n%s\nvs\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
	if err := store.MigrateUpTo(ctx, db.Pool, purgesVersion); err != nil {
		t.Fatal(err)
	}
}
