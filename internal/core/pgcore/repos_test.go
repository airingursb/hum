package pgcore

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Acceptance 2: issue keys and create repos.
func TestCreateRepo(t *testing.T) {
	e := newEnv(t)
	r, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: "kb"})
	must(t, err)
	if r.Prefix != "/kb/" || r.ID != 1 || r.Mode != core.RepoNormal {
		t.Fatalf("repo %+v", r)
	}
	r2, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: "hum"})
	must(t, err)
	if r2.ID != 2 {
		t.Fatalf("second id %d", r2.ID)
	}
	_, err = e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: "kb"})
	wantCode(t, err, apierr.AlreadyExists)
	_, err = e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: "Bad/Name"})
	wantCode(t, err, apierr.InvalidArgument)

	reader, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/docs/"}, Ops: []core.Op{core.OpRead}})
	_, err = e.svc.CreateRepo(e.ctx, reader, core.CreateRepoRequest{Name: "x"})
	wantCode(t, err, apierr.OpForbidden)
	list, err := e.svc.ListRepos(e.ctx, reader)
	must(t, err)
	if len(list) != 1 || list[0].Name != "kb" {
		t.Fatalf("reader sees %+v", list)
	}
	all, err := e.svc.ListRepos(e.ctx, e.admin)
	must(t, err)
	if len(all) != 2 {
		t.Fatalf("admin sees %d", len(all))
	}
	var n int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE action = 'repo.create' AND result = 1`).Scan(&n))
	if n != 2 {
		t.Fatalf("audit ok rows %d", n)
	}
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE action = 'repo.create' AND result = 2`).Scan(&n))
	if n != 1 {
		t.Fatalf("audit denied rows %d", n)
	}
	rep, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
	must(t, err)
	if !rep.OK {
		t.Fatalf("verify %+v", rep.FirstFailure)
	}
}

// Issue #120: export_remote is echoed by GET /repos, so CreateRepo holds it to
// the exporter's rule (remoteurl.Validate with ssh allowed). A rejected
// address leaves no row behind and is not repeated in the error.
func TestCreateRepoExportRemote(t *testing.T) {
	e := newEnv(t)
	count := func(t *testing.T, name string) int {
		t.Helper()
		var n int
		must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM repos WHERE name = $1`, name).Scan(&n))
		return n
	}
	for name, remote := range map[string]string{
		"query-token": "https://host/x.git?token=secret",
		"https-user":  "https://secret@host/x.git",
		"https-pass":  "https://u:secret@host/x.git",
		"ssh-pass":    "ssh://git:secret@host/x.git",
		"bad-scheme":  "http://host/x.git#secret",
		"dotdot":      "/srv/git/../secret",
		"newline":     "https://host/x.git\nsecret",
		"ssh-query":   "ssh://git@host/x.git?token=secret",
		"scp-query":   "git@host:x.git?token=secret",
		"ssh-frag":    "ssh://git@host/x.git#secret",
		"https-frag":  "https://host/x.git#secret",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: name, ExportRemote: remote})
			wantCode(t, err, apierr.InvalidArgument)
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Errorf("error echoes the address: %v", err)
			}
			if n := count(t, name); n != 0 {
				t.Errorf("rejected repo stored: %d rows", n)
			}
		})
	}
	for name, remote := range map[string]string{
		"https":    "https://github.com/a/b.git",
		"path":     "/srv/git/b.git",
		"file-url": "file:///srv/git/b.git",
		"scp":      "git@github.com:a/b.git",
		"ssh":      "ssh://git@github.com/a/b.git",
		"none":     "",
	} {
		t.Run(name, func(t *testing.T) {
			r, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: name, ExportRemote: remote})
			must(t, err)
			if r.ExportRemote != remote {
				t.Errorf("export_remote %q, want %q", r.ExportRemote, remote)
			}
			if n := count(t, name); n != 1 {
				t.Errorf("repo rows %d", n)
			}
		})
	}
}
