package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// Purged content stays purged through a logical export and restore (13.9):
// the restored database reads 410 PURGED with the same record and refuses
// the content again, and its chains still verify.
func TestRestoreKeepsPurge(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	objects, err := store.NewFSStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	src := newWorld(t, pgtest.New(t), objects)
	issued, err := src.svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	src.must(err)
	src.root = src.auth(issued.Secret)
	_, err = src.svc.CreateRepo(ctx, src.root, core.CreateRepoRequest{Name: "kb"})
	src.must(err)
	a, ka := src.agent("/kb/")
	secret := "password = made-up-0123456789\n"
	src.commit(a, put("/kb/conf.txt", secret))
	src.commit(a, modify("/kb/conf.txt", secret, "password = <env>\n"))
	x := core.Hash(sha256.Sum256([]byte(secret)))
	res, err := src.svc.Purge(ctx, src.root, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "made-up secret"})
	src.must(err)

	if _, err := Export(ctx, src.db.Pool, objects, "backups/hum", Watermark{}); err != nil {
		t.Fatal(err)
	}
	dst := newWorld(t, pgtest.New(t), objects)
	if err := Restore(ctx, dst.db.Pool, objects, "backups/hum"); err != nil {
		t.Fatal(err)
	}
	b := dst.auth(ka.Secret)
	r, err := dst.svc.ReadFiles(ctx, b, core.ReadFilesRequest{Version: "main@1", Files: []core.FileReadSpec{{Path: "/kb/conf.txt"}}})
	dst.must(err)
	if f := r.Files[0]; f.Purged == nil || f.Purged.Record != res.Record.ID || f.Content != nil {
		t.Fatalf("restored read %+v", f)
	}
	d, err := dst.svc.OpenDraft(ctx, b, core.OpenDraftRequest{Title: "again"})
	dst.must(err)
	_, err = dst.svc.WriteChanges(ctx, b, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put("/kb/again.txt", secret)}})
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.Purged {
		t.Fatalf("write after restore: %v", err)
	}
	root := dst.auth(issued.Secret)
	rep, err := dst.svc.VerifyAudit(ctx, root, core.VerifyOptions{})
	dst.must(err)
	if !rep.OK {
		t.Fatalf("verify after restore %+v", rep.FirstFailure)
	}
	// Neither the objects nor the backup files hold the secret.
	_ = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		if b, _ := os.ReadFile(p); bytes.Contains(b, []byte("made-up-0123456789")) {
			t.Errorf("%s holds the secret", p)
		}
		return nil
	})
}
