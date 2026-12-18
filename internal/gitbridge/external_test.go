package gitbridge

import (
	"context"
	"os"
	"strings"
	"testing"
)

// TestImportExternalRepo is the replay test of 17 (row 5) against a real
// repository: set HUM_TEST_IMPORT_REPO to a full (non-shallow) clone, e.g.
// of hum itself, to import it into the fake core and verify every commit's
// tree, then export on top of the snapshot.
func TestImportExternalRepo(t *testing.T) {
	path := os.Getenv("HUM_TEST_IMPORT_REPO")
	if path == "" {
		t.Skip("HUM_TEST_IMPORT_REPO not set")
	}
	needGit(t)
	fc := newFakeCore()
	fc.pageLimit = 1000
	fc.addRepo("hum")
	b := newBridge(t, fc)
	res, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: path})
	if err != nil {
		t.Fatal(err)
	}
	n := len(strings.Fields(gitIn(t, path, nil, "", "rev-list", "--first-parent", res.SourceHead)))
	if res.CommitsImported != n || res.TreeMismatches != 0 {
		t.Fatalf("imported %+v, first-parent chain %d", res, n)
	}
	t.Logf("imported %d commits (%d side commits, %d files verified, %d not rebuildable)", res.CommitsImported, res.SideCommitsMapped, res.FilesVerified, res.NotRebuildable)
	fc.commitMain("feat: change after cutover", agent(), t0, map[string]*string{"/hum/HUM_EXPORT_TEST": ptr("x\n")})
	ex, err := b.Export(context.Background(), admin, ExportRequest{Repo: "hum"})
	if err != nil || ex.CommitsWritten != 1 {
		t.Fatalf("export %+v %v", ex, err)
	}
}
