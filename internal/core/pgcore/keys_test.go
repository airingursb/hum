package pgcore

import (
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func TestBootstrapOnlyOnce(t *testing.T) {
	e := newEnv(t)
	if e.admin.Principal != "user:root" || !hasOp(e.admin, core.OpAdmin) {
		t.Fatalf("bad admin caller %+v", e.admin)
	}
	_, err := e.svc.Bootstrap(e.ctx, core.BootstrapRequest{Principal: "user:x", AuthorName: "X", AuthorEmail: "x@example.com", Name: "again"})
	wantCode(t, err, apierr.AlreadyExists)
}

func TestAuthenticate(t *testing.T) {
	e := newEnv(t)
	_, err := e.svc.Authenticate(e.ctx, "nonsense")
	wantCode(t, err, apierr.Unauthenticated)
	_, err = e.svc.Authenticate(e.ctx, "hum_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	wantCode(t, err, apierr.Unauthenticated)

	c, k := e.key(core.IssueKeyRequest{Paths: []string{"/docs/"}, Ops: []core.Op{core.OpRead, core.OpWrite}})
	if c.KeyID != k.Info.KeyID || c.ActorKind != core.ActorService || len(c.Paths) != 1 || c.Paths[0] != "/docs/" {
		t.Fatalf("caller %+v", c)
	}
	var used *time.Time
	must(t, e.pool.QueryRow(e.ctx, `SELECT last_used_at FROM access_keys WHERE key_id=$1`, c.KeyID).Scan(&used))
	if used == nil {
		t.Fatal("last_used_at not set")
	}
}

func TestIssueKeyNarrower(t *testing.T) {
	e := newEnv(t)
	docs, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/docs/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpIssue}})
	// wider path
	_, err := e.svc.IssueKey(e.ctx, docs, core.IssueKeyRequest{Name: "x", Kind: core.KeyService, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	wantCode(t, err, apierr.PathForbidden)
	// wider op
	_, err = e.svc.IssueKey(e.ctx, docs, core.IssueKeyRequest{Name: "x", Kind: core.KeyService, Paths: []string{"/kb/docs/a/"}, Ops: []core.Op{core.OpMerge}})
	wantCode(t, err, apierr.OpForbidden)
	// session key without session / expiry
	_, err = e.svc.IssueKey(e.ctx, docs, core.IssueKeyRequest{Name: "x", Kind: core.KeySession, Paths: []string{"/kb/docs/"}, Ops: []core.Op{core.OpRead}})
	wantCode(t, err, apierr.InvalidArgument)
	sess, k := e.keyFrom(docs, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_1", ExpiresIn: time.Hour,
		Paths: []string{"/kb/docs/a/"}, Ops: []core.Op{core.OpRead}})
	if sess.ActorKind != core.ActorAgent || k.Info.ParentKeyID != docs.KeyID || sess.AgentSession != "s_1" {
		t.Fatalf("session caller %+v", sess)
	}
	// no issue op
	_, err = e.svc.IssueKey(e.ctx, sess, core.IssueKeyRequest{Name: "x", Kind: core.KeyService, Paths: []string{"/kb/docs/a/"}, Ops: []core.Op{core.OpRead}})
	wantCode(t, err, apierr.OpForbidden)
	// another principal needs admin
	_, err = e.svc.IssueKey(e.ctx, docs, core.IssueKeyRequest{Name: "x", Kind: core.KeyService, Principal: "user:other", Paths: []string{"/kb/docs/"}, Ops: []core.Op{core.OpRead}})
	wantCode(t, err, apierr.OpForbidden)
}

func TestRevokeCascade(t *testing.T) {
	e := newEnv(t)
	parent, pk := e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpIssue}})
	child, ck := e.keyFrom(parent, core.IssueKeyRequest{Paths: []string{"/a/"}, Ops: []core.Op{core.OpRead, core.OpIssue}})
	_, gk := e.keyFrom(child, core.IssueKeyRequest{Paths: []string{"/a/b/"}, Ops: []core.Op{core.OpRead}})

	// visibility: child sees itself and grandchild, not its parent
	if _, err := e.svc.GetKey(e.ctx, child, gk.Info.KeyID); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.GetKey(e.ctx, child, pk.Info.KeyID)
	wantCode(t, err, apierr.NotFound)
	page, err := e.svc.ListKeys(e.ctx, parent, core.ListKeysRequest{})
	must(t, err)
	if len(page.Keys) != 2 {
		t.Fatalf("parent lists %d keys, want 2", len(page.Keys))
	}

	info, err := e.svc.RevokeKey(e.ctx, parent, ck.Info.KeyID, "test", nil)
	must(t, err)
	if info.RevokedAt == nil {
		t.Fatal("not revoked")
	}
	_, err = e.svc.Authenticate(e.ctx, ck.Secret)
	wantCode(t, err, apierr.KeyExpired)
	_, err = e.svc.Authenticate(e.ctx, gk.Secret)
	wantCode(t, err, apierr.KeyExpired)
	if _, err := e.svc.Authenticate(e.ctx, pk.Secret); err != nil {
		t.Fatalf("parent still valid: %v", err)
	}
	page, err = e.svc.ListKeys(e.ctx, parent, core.ListKeysRequest{})
	must(t, err)
	if len(page.Keys) != 0 {
		t.Fatalf("revoked keys listed: %d", len(page.Keys))
	}
	page, err = e.svc.ListKeys(e.ctx, parent, core.ListKeysRequest{IncludeRevoked: true})
	must(t, err)
	if len(page.Keys) != 2 {
		t.Fatalf("with revoked: %d", len(page.Keys))
	}
}

func TestExpiredKey(t *testing.T) {
	e := newEnv(t)
	_, k := e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead}, ExpiresIn: time.Hour})
	_, err := e.pool.Exec(e.ctx, `UPDATE access_keys SET expires_at = now() - interval '1 minute' WHERE key_id=$1`, k.Info.KeyID)
	must(t, err)
	_, err = e.svc.Authenticate(e.ctx, k.Secret)
	wantCode(t, err, apierr.KeyExpired)
}

func TestKeyAuditRows(t *testing.T) {
	e := newEnv(t)
	e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead}})
	var n int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE action IN ('key.bootstrap','key.issue')`).Scan(&n))
	if n != 2 {
		t.Fatalf("audit rows %d, want 2", n)
	}
}
