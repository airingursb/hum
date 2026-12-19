package main

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// threeWrites opens three drafts so the fake's audit log has ids 1..3.
func threeWrites(t *testing.T, srv *clienttest.Server) {
	t.Helper()
	for i := 0; i < 3; i++ {
		if r := run(t, srv, nil, "", "draft", "new", "t", "--paths", "/hum/"); r.code != 0 {
			t.Fatalf("draft new: exit %d: %s", r.code, r.stdout)
		}
	}
}

func TestAuditList(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	threeWrites(t, srv)

	r := run(t, srv, nil, "", "audit", "list", "--limit", "2", "--action", "draft.create")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	m := r.out(t)
	if m["ok"] != true || len(m["entries"].([]any)) != 2 || m["next_after"] != float64(2) {
		t.Fatalf("unexpected page: %s", r.stdout)
	}
	q := srv.Requests()[len(srv.Requests())-1].Query
	if !strings.Contains(q, "limit=2") || !strings.Contains(q, "action=draft.create") {
		t.Fatalf("query %q", q)
	}

	r = run(t, srv, nil, "", "audit", "list", "--jsonl", "--limit", "1")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 3 || !strings.Contains(lines[2], `"id":3`) {
		t.Fatalf("jsonl: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "audit", "list", "-H", "--after", "1")
	if r.code != 0 || !strings.Contains(r.stdout, "draft.create") || strings.Contains(r.stdout, "\n1 ") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "audit", "list", "extra")
	if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
		t.Fatalf("extra arg: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "audit")
	if r.code != apierr.ExitUsage || !strings.Contains(r.stdout, "list or verify") {
		t.Fatalf("no subcommand: exit %d: %s", r.code, r.stdout)
	}
}

func TestAuditVerifyIntact(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	threeWrites(t, srv)

	r := run(t, srv, nil, "", "audit", "verify")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stdout)
	}
	m := r.out(t)
	if m["ok"] != true || m["audit_checked"] != float64(3) || m["next"] != nil {
		t.Fatalf("unexpected report: %s", r.stdout)
	}
	req := srv.Requests()[len(srv.Requests())-1]
	if req.Method != "POST" || req.Path != "/audit:verify" || req.IdempotencyKey != "" {
		t.Fatalf("verify request: %+v", req)
	}

	r = run(t, srv, nil, "", "audit", "verify", "--audit-only", "--from-id", "2", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "audit chain ok: 2 records") || strings.Contains(r.stdout, "line main") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
	body := srv.Requests()[len(srv.Requests())-1].Body
	if !strings.Contains(body, `"audit_only":true`) || !strings.Contains(body, `"from_id":2`) {
		t.Fatalf("verify body %s", body)
	}
}

// Acceptance 17: edit one record by hand, verify names it.
func TestAuditVerifyFindsTamperedRecord(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	threeWrites(t, srv)
	if !srv.TamperAudit(2, "draft/d_forged") {
		t.Fatal("no record 2")
	}

	r := run(t, srv, nil, "", "audit", "verify")
	if r.code != apierr.ExitOther {
		t.Fatalf("want exit %d, got %d: %s", apierr.ExitOther, r.code, r.stdout)
	}
	m := r.out(t)
	ff, _ := m["first_failure"].(map[string]any)
	if m["ok"] != false || ff["id"] != float64(2) || ff["problem"] != "content_changed" || ff["chain"] != "audit" {
		t.Fatalf("unexpected report: %s", r.stdout)
	}
	rec, _ := m["record"].(map[string]any)
	if rec["id"] != float64(2) || rec["target"] != "draft/d_forged" {
		t.Fatalf("record missing or wrong: %s", r.stdout)
	}
	next, _ := m["next"].([]any)
	if len(next) == 0 || next[0] != "hum audit list --after 1 --limit 2 -H" {
		t.Fatalf("next: %s", r.stdout)
	}
	if strings.Count(r.stdout, `"ok":`) != 1 || strings.Count(r.stdout, "\n") != 1 {
		t.Fatalf("want one object with one ok: %s", r.stdout)
	}

	r = run(t, srv, nil, "", "audit", "verify", "-H")
	if r.code != apierr.ExitOther || !strings.Contains(r.stdout, "content_changed at audit id 2") ||
		!strings.Contains(r.stdout, "draft/d_forged") || !strings.Contains(r.stdout, "next:") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
}

func TestAuditVerifyErrors(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()

	srv.Fail("POST /audit:verify", clienttest.Failure{Status: 403, Code: apierr.OpForbidden})
	r := run(t, srv, nil, "", "audit", "verify")
	if r.code != apierr.ExitAuth || r.errCode(t) != "OP_FORBIDDEN" {
		t.Fatalf("forbidden: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "audit", "verify", "--from-id", "-1")
	if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
		t.Fatalf("bad from-id: exit %d: %s", r.code, r.stdout)
	}
}
