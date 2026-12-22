package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

func schemaDSN(db *pgtest.DB) string {
	sep := "?"
	if strings.Contains(db.DSN, "?") {
		sep = "&"
	}
	return db.DSN + sep + "search_path=" + db.Schema
}

func TestUsage(t *testing.T) {
	var out, errb bytes.Buffer
	env := func(string) string { return "" }
	if code := run(context.Background(), nil, env, &out, &errb); code != 2 {
		t.Fatalf("no args: %d", code)
	}
	if code := run(context.Background(), []string{"nope"}, env, &out, &errb); code != 2 {
		t.Fatalf("unknown command: %d", code)
	}
	if code := run(context.Background(), []string{"export", "--fs-dir", t.TempDir()}, env, &out, &errb); code != 2 || !strings.Contains(errb.String(), "HUM_PG_DSN") {
		t.Fatalf("missing dsn: %d %s", code, errb.String())
	}
	errb.Reset()
	if code := run(context.Background(), []string{"restore", "--dsn", "postgres://x"}, env, &out, &errb); code != 2 || !strings.Contains(errb.String(), "HUM_FS_DIR") {
		t.Fatalf("missing object storage: %d %s", code, errb.String())
	}
}

func TestExportRestoreCommands(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	objects, err := store.NewFSStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	src := pgtest.New(t)
	svc, err := pgcore.New(pgcore.Config{Pool: src.Pool, Objects: objects})
	if err != nil {
		t.Fatal(err)
	}
	k, err := svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	if err != nil {
		t.Fatal(err)
	}
	root, err := svc.Authenticate(ctx, k.Secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateRepo(ctx, root, core.CreateRepoRequest{Name: "kb"}); err != nil {
		t.Fatal(err)
	}
	commit := func(path string) {
		d, err := svc.OpenDraft(ctx, root, core.OpenDraftRequest{Title: path})
		if err != nil {
			t.Fatal(err)
		}
		w, err := svc.WriteChanges(ctx, root, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{{Path: path, Op: core.OpAdd, Content: []byte(path)}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Merge(ctx, root, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev}); err != nil {
			t.Fatal(err)
		}
	}
	commit("/kb/a/one.md")

	env := map[string]string{"HUM_PG_DSN": schemaDSN(src), "HUM_FS_DIR": dir, "HUM_BACKUP_PREFIX": "bk/test"}
	getenv := func(k string) string { return env[k] }
	var out, errb bytes.Buffer
	if code := run(ctx, []string{"export"}, getenv, &out, &errb); code != 0 {
		t.Fatalf("export: %d %s", code, errb.String())
	}
	if !strings.Contains(out.String(), `"full":true`) {
		t.Fatalf("first export should be full: %s", out.String())
	}
	commit("/kb/b/two.md")
	out.Reset()
	if code := run(ctx, []string{"export"}, getenv, &out, &errb); code != 0 {
		t.Fatalf("export: %d %s", code, errb.String())
	}
	if !strings.Contains(out.String(), `"full":false`) {
		t.Fatalf("second export should be incremental: %s", out.String())
	}

	// restore into a database without the migrations: --migrate runs them
	dst := pgtest.NewEmpty(t)
	out.Reset()
	if code := run(ctx, []string{"restore", "--migrate", "--dsn", schemaDSN(dst)}, getenv, &out, &errb); code != 0 {
		t.Fatalf("restore: %d %s", code, errb.String())
	}
	var n, pv int64
	if err := dst.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM changesets), (SELECT count(*) FROM path_versions WHERE to_seq IS NULL)`).Scan(&n, &pv); err != nil {
		t.Fatal(err)
	}
	if n != 2 || pv != 2 {
		t.Fatalf("restored %d changesets, %d live files", n, pv)
	}
	// a second restore is refused: the target is not empty
	if code := run(ctx, []string{"restore", "--dsn", schemaDSN(dst)}, getenv, &out, &errb); code != 1 {
		t.Fatalf("restore into a used database: %d", code)
	}
}
