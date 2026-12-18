package pgcore

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Acceptance 17: hand-edit one audit row, verify names it.
func TestVerifyAuditFindsTamperedRow(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 3; i++ {
		e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead}})
	}
	rep, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
	must(t, err)
	if !rep.OK || rep.AuditChecked != 4 || rep.FirstFailure != nil {
		t.Fatalf("clean chain: %+v", rep)
	}
	_, err = e.pool.Exec(e.ctx, `UPDATE audit_log SET target = 'key/k_forged' WHERE id = 3`)
	must(t, err)
	rep, err = e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{AuditOnly: true})
	must(t, err)
	if rep.OK || rep.FirstFailure == nil || rep.FirstFailure.ID != 3 || rep.FirstFailure.Problem != core.VerifyContentChanged || rep.FirstFailure.Chain != "audit" {
		t.Fatalf("tampered: %+v %+v", rep, rep.FirstFailure)
	}

	// deleting a row is a gap
	_, err = e.pool.Exec(e.ctx, `UPDATE audit_log SET target = 'key/'||key_id WHERE id = 3; DELETE FROM audit_log WHERE id = 2`)
	must(t, err)
	rep, err = e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{AuditOnly: true})
	must(t, err)
	if rep.FirstFailure == nil || rep.FirstFailure.ID > 3 {
		t.Fatalf("gap: %+v", rep.FirstFailure)
	}
}

func TestAuditNeedsAdmin(t *testing.T) {
	e := newEnv(t)
	c, _ := e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead}})
	_, err := e.svc.VerifyAudit(e.ctx, c, core.VerifyOptions{})
	wantCode(t, err, apierr.OpForbidden)
	_, err = e.svc.ListAudit(e.ctx, c, core.AuditQuery{})
	wantCode(t, err, apierr.OpForbidden)
	page, err := e.svc.ListAudit(e.ctx, e.admin, core.AuditQuery{Action: "key.issue"})
	must(t, err)
	if len(page.Entries) != 2 {
		t.Fatalf("entries %d", len(page.Entries))
	}
}
