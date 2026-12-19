package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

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
