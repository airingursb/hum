// Package pgtest gives tests a migrated PostgreSQL schema of their own.
//
// Tests that need PostgreSQL call New; it skips the test when HUM_TEST_PG_DSN
// is unset. Start a throwaway server with scripts/dev-pg.sh:
//
//	HUM_TEST_PG_DSN="$(scripts/dev-pg.sh start)" go test ./...
package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/store"
)

// EnvDSN names the variable holding the test server's DSN.
const EnvDSN = "HUM_TEST_PG_DSN"

// DB is one test's schema.
type DB struct {
	Pool   *pgxpool.Pool
	DSN    string
	Schema string
}

// New creates an empty schema, opens a pool whose search_path is that schema,
// runs every migration, and drops the schema when the test ends.
func New(t testing.TB) *DB {
	t.Helper()
	db := NewEmpty(t)
	if _, err := store.Migrate(context.Background(), db.Pool, nil); err != nil {
		t.Fatalf("pgtest: migrate: %v", err)
	}
	return db
}

// NewEmpty is New without the migrations.
func NewEmpty(t testing.TB) *DB {
	t.Helper()
	dsn := os.Getenv(EnvDSN)
	if dsn == "" {
		t.Skipf("pgtest: %s not set; start one with scripts/dev-pg.sh", EnvDSN)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var b [6]byte
	_, _ = rand.Read(b[:])
	schema := "t_" + hex.EncodeToString(b[:])

	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgtest: connect: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatalf("pgtest: create schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})

	pool, err := pgxpool.NewWithConfig(ctx, mustConfig(t, dsn, schema))
	if err != nil {
		t.Fatalf("pgtest: open: %v", err)
	}
	t.Cleanup(pool.Close)
	return &DB{Pool: pool, DSN: dsn, Schema: schema}
}

func mustConfig(t testing.TB, dsn, schema string) *pgxpool.Config {
	t.Helper()
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("pgtest: parse dsn: %v", err)
	}
	pc.ConnConfig.RuntimeParams["search_path"] = schema
	pc.MaxConns = 8
	return pc
}
