package pgcore

import (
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
