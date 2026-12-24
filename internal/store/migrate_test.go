package store_test

import (
	"bytes"
	"context"
	"strconv"
	"testing"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

const wantVersion = 7

func TestMigrateUpDown(t *testing.T) {
	ctx := context.Background()
	db := pgtest.NewEmpty(t)

	if err := store.Ready(ctx, db.Pool); err == nil {
		t.Fatal("Ready on an empty schema succeeded")
	}
	v, err := store.Migrate(ctx, db.Pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v != wantVersion {
		t.Fatalf("version = %d, want %d", v, wantVersion)
	}
	if err := store.Ready(ctx, db.Pool); err != nil {
		t.Fatalf("Ready after migrate: %v", err)
	}
	// Running again is a no-op.
	if v, err := store.Migrate(ctx, db.Pool, nil); err != nil || v != wantVersion {
		t.Fatalf("second Migrate = %d, %v", v, err)
	}

	if n := countTables(t, db); n != 31+1+5+2+1+1 { // 0001's tables + 0003's retention_queue + 0004's five + 0005's two + 0006's purges + goose_db_version
		t.Fatalf("tables after up = %d", n)
	}
	var head int64
	var hash []byte
	if err := db.Pool.QueryRow(ctx, `SELECT head_seq, head_hash FROM refs WHERE name = 'main'`).Scan(&head, &hash); err != nil {
		t.Fatal(err)
	}
	if head != 0 || !bytes.Equal(hash, make([]byte, 32)) {
		t.Fatalf("main seed = %d %x", head, hash)
	}
	var root int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM paths WHERE path = '/' AND is_dir AND depth = 0`).Scan(&root); err != nil || root != 1 {
		t.Fatalf("root path rows = %d, %v", root, err)
	}

	if err := store.MigrateDown(ctx, db.Pool, 0); err != nil {
		t.Fatal(err)
	}
	if n := countTables(t, db); n != 1 { // only goose_db_version is left
		t.Fatalf("tables after down = %d", n)
	}
	if v, err := store.Migrate(ctx, db.Pool, nil); err != nil || v != wantVersion {
		t.Fatalf("Migrate after down = %d, %v", v, err)
	}
}

// TestResponseColumnKeepsBytes pins why 0002 exists: jsonb would rewrite the
// stored body, bytea keeps it.
func TestResponseColumnKeepsBytes(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	body := []byte(`{"seq": 7,  "draft_id":"d_1"}` + "\n")

	var asJSONB string
	if err := db.Pool.QueryRow(ctx, `SELECT $1::text::jsonb::text`, string(body)).Scan(&asJSONB); err != nil {
		t.Fatal(err)
	}
	if asJSONB == string(body) {
		t.Fatal("jsonb kept the bytes; 0002 would not be needed")
	}

	var typ string
	if err := db.Pool.QueryRow(ctx, `SELECT data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'idempotency_keys' AND column_name = 'response'`).Scan(&typ); err != nil {
		t.Fatal(err)
	}
	if typ != "bytea" {
		t.Fatalf("response column type = %s", typ)
	}
}

func countTables(t *testing.T, db *pgtest.DB) int {
	t.Helper()
	var n int
	err := db.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_schema = $1`, db.Schema).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestOpenThenMigrate: Open must work on an empty schema so humd can migrate
// on the same pool (#37 review); Ready is what checks the schema.
func TestOpenThenMigrate(t *testing.T) {
	ctx := context.Background()
	empty := pgtest.NewEmpty(t)
	pool, err := store.Open(ctx, store.DBConfig{DSN: empty.DSN, SearchPath: empty.Schema})
	if err != nil {
		t.Fatalf("Open on an empty schema: %v", err)
	}
	defer pool.Close()
	if err := store.Ready(ctx, pool); err == nil {
		t.Fatal("Ready before Migrate succeeded")
	}
	if _, err := store.Migrate(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Ready(ctx, pool); err != nil {
		t.Fatalf("Ready after Migrate: %v", err)
	}
}

// TestOlderBinaryOnNewerSchema is a rolling upgrade: the new version has
// run its migration (here: a nullable column on two tables and goose
// version wantVersion+1) while instances of the old version still serve and
// restart. The old binary's start-up Migrate must accept the newer schema
// (goose only refuses missing versions lower than the database's), its
// readiness check must pass and its statements must not trip over the new
// columns. For this to hold a migration only adds; what it makes unused is
// removed in a later release.
func TestOlderBinaryOnNewerSchema(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	for _, q := range []string{
		`ALTER TABLE drafts ADD COLUMN later_col text`,
		`ALTER TABLE idempotency_keys ADD COLUMN later_col integer`,
		`INSERT INTO goose_db_version (version_id, is_applied) VALUES (` + strconv.Itoa(wantVersion+1) + `, true)`,
	} {
		if _, err := db.Pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	v, err := store.Migrate(ctx, db.Pool, nil)
	if err != nil || v != wantVersion+1 {
		t.Fatalf("old binary's Migrate on a newer schema = %d, %v", v, err)
	}
	if err := store.Ready(ctx, db.Pool); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	idem := store.NewIdemStore(db.Pool)
	rec := api.IdemRecord{ScopeHash: api.ScopeHash("user:a", "POST", "/api/v1/drafts", "k"), Principal: "user:a",
		Method: "POST", Route: "/api/v1/drafts", Key: "k", RequestSHA256: make([]byte, 32)}
	got, ok, err := idem.Reserve(ctx, rec, core.IdempotencyLease)
	if err != nil || !ok {
		t.Fatalf("Reserve on the newer schema: %v %v", ok, err)
	}
	if err := idem.Complete(ctx, rec.ScopeHash, got.LockedUntil, 200, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
}
