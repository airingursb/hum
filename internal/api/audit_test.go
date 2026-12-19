package api

import (
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func TestListAudit(t *testing.T) {
	h := newHarness(t)
	var got core.AuditQuery
	h.core.listAudit = func(c core.Caller, q core.AuditQuery) (core.AuditPage, error) {
		got = q
		at := time.Date(2026, 12, 19, 8, 0, 0, 123456789, time.UTC)
		e := core.AuditEntry{ID: 41, At: at, Principal: "user:alice", KeyID: "k_1", Action: "draft.merge", Target: "main@1043",
			Result: core.AuditDenied, ErrorCode: "OP_FORBIDDEN", PrevHash: core.Hash{}, Hash: hashOf(5)}
		next := int64(41)
		if q.After > 0 {
			next = 0
		}
		return core.AuditPage{Entries: []core.AuditEntry{e}, NextAfter: next}, nil
	}
	r := h.do("GET", "/api/v1/audit?principal=user:alice&action=draft.merge&limit=5", secretAdmin, "", nil)
	m := r.json(t)
	e := m["entries"].([]any)[0].(map[string]any)
	if r.status != 200 || got.Principal != "user:alice" || got.Action != "draft.merge" || got.Limit != 5 || got.After != 0 ||
		m["next_after"] != float64(41) || e["at"] != "2026-12-19T08:00:00.123456Z" || e["result"] != "denied" ||
		e["error_code"] != "OP_FORBIDDEN" || e["on_behalf_of"] != nil || e["detail"] != nil ||
		e["prev_hash"] != hashStr(core.Hash{}) || e["hash"] != hashStr(hashOf(5)) {
		t.Fatalf("audit: %d %s", r.status, r.body)
	}
	r = h.do("GET", "/api/v1/audit?after=41", secretAdmin, "", nil)
	if m := r.json(t); r.status != 200 || got.After != 41 || got.Limit != core.DefaultPageLimit || m["next_after"] != nil {
		t.Fatalf("audit end: %d %s", r.status, r.body)
	}
	calls := h.core.count("ListAudit")
	for _, q := range []string{"?after=-1", "?after=x", "?limit=0", "?limit=1001"} {
		h.do("GET", "/api/v1/audit"+q, secretAdmin, "", nil).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("GET", "/api/v1/audit", secretWriter, "", nil).errObj(t, 403, apierr.OpForbidden)
	if h.core.count("ListAudit") != calls {
		t.Fatal("bad requests reached core")
	}
}

func TestVerifyAudit(t *testing.T) {
	h := newHarness(t)
	var got core.VerifyOptions
	h.core.verifyAudit = func(c core.Caller, o core.VerifyOptions) (core.VerifyReport, error) {
		got = o
		if o.FromID == 999 {
			return core.VerifyReport{}, &core.Error{Code: apierr.InvalidArgument, Message: "no such anchor"}
		}
		rep := core.VerifyReport{OK: true, AuditChecked: 40, Lines: []core.LineVerify{{Ref: "main", Checked: 1043, OK: true}}}
		if o.AuditOnly {
			rep = core.VerifyReport{OK: false, AuditChecked: 12, FirstFailure: &core.VerifyFailure{Chain: "audit", ID: 12,
				At: time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC), Action: "key.issue", Problem: core.VerifyChainBroken}}
		}
		return rep, nil
	}
	r := h.do("POST", "/api/v1/audit:verify", secretAdmin, "", nil)
	m := r.json(t)
	if r.status != 200 || got != (core.VerifyOptions{}) || m["ok"] != true || m["audit_checked"] != float64(40) || m["first_failure"] != nil ||
		m["lines"].([]any)[0].(map[string]any)["checked"] != float64(1043) {
		t.Fatalf("verify: %d %s", r.status, r.body)
	}
	r = h.do("POST", "/api/v1/audit:verify", secretAdmin, "", map[string]any{"audit_only": true, "from_id": 5})
	m = r.json(t)
	f, _ := m["first_failure"].(map[string]any)
	if r.status != 200 || !got.AuditOnly || got.FromID != 5 || m["ok"] != false || f["chain"] != "audit" || f["id"] != float64(12) ||
		f["problem"] != "chain_broken" || f["action"] != "key.issue" || len(m["lines"].([]any)) != 0 {
		t.Fatalf("verify failure: %d %s", r.status, r.body)
	}
	h.do("POST", "/api/v1/audit:verify", secretAdmin, "", map[string]any{"from_id": 999}).errObj(t, 400, apierr.InvalidArgument)
	calls := h.core.count("VerifyAudit")
	h.do("POST", "/api/v1/audit:verify", secretAdmin, "", map[string]any{"from_id": -1}).errObj(t, 400, apierr.InvalidArgument)
	h.do("POST", "/api/v1/audit:verify", secretAdmin, "", "{").errObj(t, 400, apierr.InvalidArgument)
	h.do("POST", "/api/v1/audit:verify", secretWriter, "", nil).errObj(t, 403, apierr.OpForbidden)
	if h.core.count("VerifyAudit") != calls {
		t.Fatal("bad requests reached core")
	}
}
