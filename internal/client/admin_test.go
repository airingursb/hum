package client_test

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestRefs(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	c, _ := newClient(t, srv)

	rl, err := c.Refs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rl.Refs) != 1 || rl.Refs[0].Name != "main" || rl.Refs[0].HeadSeq != 1 || rl.Refs[0].Frozen {
		t.Fatalf("unexpected refs: %+v", rl.Refs)
	}
}

func TestKeys(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	k, err := c.IssueKey(ctx, client.IssueKeyRequest{Kind: "person", Paths: []string{"/hum/docs/"},
		Ops: []string{"read", "write"}, ExpiresIn: 3600}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(k.Secret, "hum_") || k.Key.KeyID == "" || k.Key.CanMerge {
		t.Fatalf("unexpected issued key: %+v", k)
	}
	if req := srv.Requests()[0]; req.Method != "POST" || req.Path != "/keys" || req.IdempotencyKey == "" {
		t.Fatalf("unexpected request: %+v", req)
	}

	list, err := c.ListKeys(ctx, client.ListKeysRequest{})
	if err != nil || len(list.Keys) != 1 || list.Keys[0].KeyID != k.Key.KeyID {
		t.Fatalf("list: %v %+v", err, list)
	}
	got, err := c.GetKey(ctx, k.Key.KeyID)
	if err != nil || got.KeyID != k.Key.KeyID {
		t.Fatalf("get: %v %+v", err, got)
	}
	rev, err := c.RevokeKey(ctx, k.Key.KeyID, "rotated", "")
	if err != nil || rev.RevokedAt == nil {
		t.Fatalf("revoke: %v %+v", err, rev)
	}
	last := srv.Requests()[len(srv.Requests())-1]
	if last.Method != "DELETE" || last.Query != "reason=rotated" || last.IdempotencyKey == "" {
		t.Fatalf("unexpected revoke request: %+v", last)
	}
	if list, _ := c.ListKeys(ctx, client.ListKeysRequest{}); len(list.Keys) != 0 {
		t.Fatalf("revoked key still listed: %+v", list.Keys)
	}
	if list, _ := c.ListKeys(ctx, client.ListKeysRequest{IncludeRevoked: true}); len(list.Keys) != 1 {
		t.Fatalf("include_revoked: %+v", list.Keys)
	}

	_, err = c.GetKey(ctx, "k_01JFR4XXXXXXXXXXXXXXXXXXXX")
	if ce, ok := client.AsError(err); !ok || ce.Code != apierr.NotFound {
		t.Fatalf("want NOT_FOUND, got %v", err)
	}
}

func TestAuditListAndVerify(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	// three writes -> three records
	for i := 0; i < 3; i++ {
		if _, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "t", Paths: []string{"/hum/"}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	page, err := c.ListAudit(ctx, client.AuditQuery{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 2 || page.NextAfter == nil || *page.NextAfter != 2 || page.Entries[0].Action != "draft.create" {
		t.Fatalf("unexpected page: %+v", page)
	}
	page, err = c.ListAudit(ctx, client.AuditQuery{After: *page.NextAfter})
	if err != nil || len(page.Entries) != 1 || page.NextAfter != nil || page.Entries[0].PrevHash == "" {
		t.Fatalf("second page: %v %+v", err, page)
	}

	before := len(srv.Requests())
	rep, err := c.VerifyAudit(ctx, client.VerifyRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.AuditChecked != 3 || rep.FirstFailure != nil || len(rep.Lines) != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if req := srv.Requests()[before]; req.Method != "POST" || req.Path != "/audit:verify" || req.IdempotencyKey != "" {
		t.Fatalf("verify request: %+v", req)
	}

	srv.TamperAudit(2, "draft/d_forged")
	rep, err = c.VerifyAudit(ctx, client.VerifyRequest{AuditOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || rep.FirstFailure == nil || rep.FirstFailure.ID != 2 || rep.FirstFailure.Problem != "content_changed" ||
		rep.FirstFailure.Chain != "audit" || rep.AuditChecked != 1 {
		t.Fatalf("tampered report: %+v %+v", rep, rep.FirstFailure)
	}
}
