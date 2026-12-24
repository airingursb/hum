package gitbridge_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	gb "github.com/airingursb/hum/internal/gitbridge"
)

// After a purge (13.9), an export or a bundle that would carry the purged
// content into git fails with PURGED instead of a broken commit, and the
// export remote and the object store are left as they were.
func TestExportAndBundleAfterPurge(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	const name = "leak"
	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
	secret := "token=gitbridge-purge-canary-1\n"
	e.mergeChanges(t, "feat: start", change{"/leak/a.txt", str(secret)}, change{"/leak/b.txt", str("b\n")})
	r, err := e.svc.ReadFiles(ctx, e.admin, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: "/leak/a.txt"}}})
	if err != nil {
		t.Fatal(err)
	}
	blob := r.Files[0].Blob
	e.mergeChanges(t, "fix: drop the token", change{"/leak/a.txt", str("token=<redacted>\n")})
	res, err := e.svc.Purge(ctx, e.admin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &blob}, Reason: "leaked token"})
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if res.Record.ID == 0 {
		t.Fatalf("purge result %+v", res)
	}
	isPurged := func(what string, err error) {
		t.Helper()
		var ce *core.Error
		if !errors.As(err, &ce) || ce.Code != apierr.Purged {
			t.Fatalf("%s: %v, want PURGED", what, err)
		}
		if strings.Contains(err.Error(), "canary") {
			t.Fatalf("%s: the error carries the content: %v", what, err)
		}
	}

	bare := filepath.Join(t.TempDir(), "remote.git")
	bgit(t, filepath.Dir(bare), "", "init", "-q", "--bare", bare)
	_, err = e.bridge.Export(ctx, e.admin, gb.ExportRequest{Repo: name, Push: true, Remote: bare})
	isPurged("export", err)
	if _, err := bgitErr(bare, "", "rev-parse", "--verify", "-q", "main"); err == nil {
		t.Fatal("the export remote got a main branch")
	}
	_, err = e.bridge.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Level: lv(1)})
	isPurged("bundle", err)
	for _, dir := range []string{e.dirs.main, e.dirs.l2} {
		_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() {
				return nil
			}
			if b, _ := os.ReadFile(p); strings.Contains(string(b), "canary") {
				t.Errorf("object %s still holds the content", p)
			}
			if strings.Contains(p, "bundles") {
				t.Errorf("a bundle was written: %s", p)
			}
			return nil
		})
	}
}
