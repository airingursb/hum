package gitbridge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// A local path written as file:///abs/path is the same remote as /abs/path
// (issue #22 review): accepted, checked like the path, and passed on plain.
func TestNormalizeRemote(t *testing.T) {
	for in, want := range map[string]string{
		"file:///srv/git/hum.git":          "/srv/git/hum.git",
		"FILE:///srv/git/hum.git":          "/srv/git/hum.git",
		"file://localhost/srv/git/hum.git": "/srv/git/hum.git",
		"file:///srv/a%2e%2e/x":            "/srv/a../x",
		"file:///srv/%2e%2e/x":             "/srv/../x",
		"file://otherhost/srv/x":           "file://otherhost/srv/x",
		"file://u@localhost/srv/x":         "file://u@localhost/srv/x",
		"file:///srv/x?y=1":                "file:///srv/x?y=1",
		"file:///srv/x#f":                  "file:///srv/x#f",
		"/srv/git/hum.git":                 "/srv/git/hum.git",
		"https://github.com/a/b.git":       "https://github.com/a/b.git",
	} {
		if got := NormalizeRemote(in); got != want {
			t.Errorf("NormalizeRemote(%q) = %q, want %q", in, got, want)
		}
	}
	for _, ok := range []string{"file:///srv/git/hum.git", "file://localhost/srv/git/hum.git"} {
		for _, ssh := range []bool{false, true} {
			if err := ValidateRemote(ok, ssh); err != nil {
				t.Errorf("%q (ssh %v) rejected: %v", ok, ssh, err)
			}
		}
	}
	for _, bad := range []string{"file:///srv/../etc", "file:///srv/%2e%2e/etc", "file:///srv/a%20b",
		"file://otherhost/srv/x", "file://u@localhost/srv/x", "file:///srv/x?y=1", "file:relative/x", "file://"} {
		if err := ValidateRemote(bad, true); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestImportFromFileURL(t *testing.T) {
	src := buildSourceRepo(t)
	fc := newFakeCore()
	fc.addRepo("hum")
	b := newBridge(t, fc)
	res, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: "file://" + src.dir})
	if err != nil {
		t.Fatal(err)
	}
	chain := strings.Fields(src.git("rev-list", "--first-parent", "--reverse", "main"))
	if res.CommitsImported != len(chain) || res.SourceHead != chain[len(chain)-1] {
		t.Fatalf("imported %d of %d, head %s", res.CommitsImported, len(chain), res.SourceHead)
	}
}

func TestStartJobsStorePlainPath(t *testing.T) {
	src := buildSourceRepo(t)
	fc := newFakeCore()
	fc.addRepo("hum")
	r := newRunner(t, fc, NewMemJobStore())
	j, err := r.StartImport(context.Background(), admin, "hum", ImportParams{RemoteURL: "file://" + src.dir})
	if err != nil {
		t.Fatal(err)
	}
	var ip ImportParams
	if err := json.Unmarshal(j.Params, &ip); err != nil || ip.RemoteURL != src.dir {
		t.Fatalf("import params %s (%v)", j.Params, err)
	}
	j, err = r.StartExport(context.Background(), admin, "hum", ExportParams{Push: true, Remote: "file://" + src.dir})
	if err != nil {
		t.Fatal(err)
	}
	var ep ExportParams
	if err := json.Unmarshal(j.Params, &ep); err != nil || ep.Remote != src.dir {
		t.Fatalf("export params %s (%v)", j.Params, err)
	}
	if _, err := r.StartImport(context.Background(), admin, "hum", ImportParams{RemoteURL: "file:///a/%2e%2e/b"}); err == nil {
		t.Fatal("file URL with .. accepted")
	}
}

func TestExportPushToFileURL(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	remote := bareRemote(t)
	b := newBridge(t, fc)
	res, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: "file://" + remote})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Pushed || res.Remote == nil || *res.Remote != remote {
		t.Fatalf("result %+v", res)
	}
	if head := gitIn(t, remote, nil, "", "rev-parse", "refs/heads/main"); head != res.Head {
		t.Fatalf("remote head %s, result %s", head, res.Head)
	}
}
