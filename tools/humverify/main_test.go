package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
	"github.com/airingursb/hum/internal/store/verify"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestUsage(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"no dsn", []string{"-fs-dir", dir}, nil, "HUM_PG_DSN"},
		{"no objects", nil, map[string]string{"HUM_PG_DSN": "postgres://x/y"}, "no object store"},
		{"s3 incomplete", nil, map[string]string{"HUM_PG_DSN": "postgres://x/y", "HUM_S3_ENDPOINT": "http://s3"}, "HUM_S3_"},
		{"zero versions", []string{"-versions", "0", "-fs-dir", dir}, map[string]string{"HUM_PG_DSN": "postgres://x/y"}, "-versions"},
		{"extra arg", []string{"-fs-dir", dir, "now"}, map[string]string{"HUM_PG_DSN": "postgres://x/y"}, "unexpected argument"},
		{"missing dir", []string{"-fs-dir", filepath.Join(dir, "nope")}, map[string]string{"HUM_PG_DSN": "postgres://x/y"}, "object directory"},
		{"negative statement timeout", []string{"-fs-dir", dir, "-statement-timeout", "-1s"}, map[string]string{"HUM_PG_DSN": "postgres://x/y"}, "-statement-timeout"},
	} {
		var out, errb bytes.Buffer
		if code := run(context.Background(), tc.args, env(tc.env), &out, &errb); code != exitUsage {
			t.Errorf("%s: exit %d, want %d (%s)", tc.name, code, exitUsage, errb.String())
		}
		if !strings.Contains(errb.String(), tc.want) {
			t.Errorf("%s: stderr %q lacks %q", tc.name, errb.String(), tc.want)
		}
	}
}

func TestHelpExplainsFull(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"--help"}, env(nil), &out, &errb); code != exitOK {
		t.Fatalf("help: exit %d", code)
	}
	for _, want := range []string{"-full", "still rebuilt only at -versions", "-versions -1", "-allow-skip", "-statement-timeout", "read-only replica"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("help lacks %q:\n%s", want, errb.String())
		}
	}
}

func TestParseDefaults(t *testing.T) {
	c, err := parse([]string{"--allow-skip", "--fs-dir", t.TempDir()}, env(map[string]string{"HUM_PG_DSN": "postgres://x/y"}), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if !c.opts.AllowSkip || c.stmtTimeout != defaultStatementTimeout || defaultStatementTimeout != 10*time.Minute {
		t.Fatalf("config %+v", c)
	}
	p := sessionParams(90 * time.Second)
	if p["default_transaction_read_only"] != "on" || p["statement_timeout"] != "90000" {
		t.Fatalf("session params %v", p)
	}
}

// Every connection humverify opens is read-only and has the timeout.
func TestSessionReadOnly(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	c, err := parse([]string{"-statement-timeout", "1500ms", "-checks", "audit"}, env(map[string]string{"HUM_PG_DSN": dsnFor(db)}), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := openPool(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var ro, st string
	if err := pool.QueryRow(ctx, `SELECT current_setting('default_transaction_read_only'), current_setting('statement_timeout')`).Scan(&ro, &st); err != nil {
		t.Fatal(err)
	}
	if ro != "on" || st != "1500ms" {
		t.Fatalf("read only %q, statement_timeout %q", ro, st)
	}
	_, err = pool.Exec(ctx, `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
	  VALUES ($1, 1, 1, 1, 0, $2, true, now())`, make([]byte, 32), make([]byte, 20))
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "25006" { // read_only_sql_transaction
		t.Fatalf("write through humverify's pool: %v", err)
	}
	if _, err := pool.Exec(ctx, `SELECT pg_sleep(3)`); !errors.As(err, &pgErr) || pgErr.Code != "57014" { // query_canceled
		t.Fatalf("statement_timeout not applied: %v", err)
	}
}

// A blob that cannot be decoded fails the run unless --allow-skip.
func TestAllowSkip(t *testing.T) {
	db := pgtest.New(t)
	dir := t.TempDir()
	e := env(map[string]string{"HUM_PG_DSN": dsnFor(db), "HUM_FS_DIR": dir})
	sum := sha256.Sum256([]byte("zstd\n"))
	objs, err := store.NewFSStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Put(context.Background(), store.BlobKey(1, sum, true), 4, strings.NewReader("zzzz")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(context.Background(), `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
	  VALUES ($1, 1, 5, 4, 1, $2, true, now())`, sum[:], make([]byte, 20)); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"-full", "-checks", "content"}, e, &out, &errb); code != exitProblems {
		t.Fatalf("undecodable blob: exit %d\n%s", code, errb.String())
	}
	if !strings.HasPrefix(errb.String(), "hum verify FAILED (1 blob(s) could not be decoded and were not hash-checked") {
		t.Fatalf("summary %q", errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := run(context.Background(), []string{"-full", "-checks", "content", "--allow-skip"}, e, &out, &errb); code != exitOK {
		t.Fatalf("--allow-skip: exit %d\n%s", code, errb.String())
	}
	var rep verify.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.Skipped != 1 || !rep.AllowSkip {
		t.Fatalf("report %+v", rep)
	}
}

// dsnFor points the DSN at the test's schema.
func dsnFor(db *pgtest.DB) string {
	switch {
	case strings.Contains(db.DSN, "://") && strings.Contains(db.DSN, "?"):
		return db.DSN + "&search_path=" + db.Schema
	case strings.Contains(db.DSN, "://"):
		return db.DSN + "?search_path=" + db.Schema
	default:
		return db.DSN + " search_path=" + db.Schema
	}
}

func TestRunAgainstDatabase(t *testing.T) {
	db := pgtest.New(t)
	dir := t.TempDir()
	e := env(map[string]string{"HUM_PG_DSN": dsnFor(db), "HUM_FS_DIR": dir})

	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"-seed", "9"}, e, &out, &errb); code != exitOK {
		t.Fatalf("empty deployment: exit %d\n%s\n%s", code, out.String(), errb.String())
	}
	var rep verify.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("report is not JSON: %v\n%s", err, out.String())
	}
	if !rep.OK || rep.Seed != 9 || len(rep.Checks) != 3 {
		t.Fatalf("report %+v", rep)
	}
	if !strings.HasPrefix(errb.String(), "hum verify OK") {
		t.Fatalf("summary %q", errb.String())
	}

	// A registered blob whose object is not there.
	sum := sha256.Sum256([]byte("gone\n"))
	if _, err := db.Pool.Exec(context.Background(), `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
	  VALUES ($1, 1, 5, 5, 0, $2, true, now())`, sum[:], make([]byte, 20)); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "report.json")
	out.Reset()
	errb.Reset()
	if code := run(context.Background(), []string{"-full", "-out", report}, e, &out, &errb); code != exitProblems {
		t.Fatalf("missing object: exit %d\n%s", code, errb.String())
	}
	if out.Len() != 0 || !strings.Contains(errb.String(), "object_missing") {
		t.Fatalf("stdout %q stderr %q", out.String(), errb.String())
	}

	// Only the audit check: no object store needed, and it passes.
	out.Reset()
	errb.Reset()
	noObj := env(map[string]string{"HUM_PG_DSN": dsnFor(db)})
	if code := run(context.Background(), []string{"-checks", "audit,tree"}, noObj, &out, &errb); code != exitOK {
		t.Fatalf("audit only: exit %d\n%s", code, errb.String())
	}
	// Unknown check names are usage errors.
	if code := run(context.Background(), []string{"-checks", "audit,bogus"}, noObj, &out, &errb); code != exitUsage {
		t.Fatalf("bogus check: exit %d", code)
	}
}
