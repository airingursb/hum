package api

import (
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// Audit endpoints (13.7, 13.10, D18). Admin only (x-hum-ops); core checks
// again.

// auditTime renders audit_log.at with microseconds, the precision the
// "hum-audit-v1" hash text uses (D18), so a client can recompute the chain
// from GET /audit.
func auditTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000Z07:00") }

func int64Param(q url.Values, name string, def, min int64) (int64, error) {
	v := q.Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < min {
		return 0, badArg("query parameter " + name + " must be an integer of " + strconv.FormatInt(min, 10) + " or more")
	}
	return n, nil
}

func (rc *reqCtx) listAudit() (int, any, error) {
	q := rc.r.URL.Query()
	after, err := int64Param(q, "after", 0, 0)
	if err != nil {
		return 0, nil, err
	}
	limit, err := intParam(q, "limit", core.DefaultPageLimit, 1, core.MaxPageLimit)
	if err != nil {
		return 0, nil, err
	}
	page, err := rc.s.core.ListAudit(rc.r.Context(), rc.caller, core.AuditQuery{After: after, Principal: q.Get("principal"), Action: q.Get("action"), Limit: limit})
	if err != nil {
		return 0, nil, err
	}
	out := wireAuditList{Entries: make([]wireAuditEntry, 0, len(page.Entries)), NextAfter: int64Ptr(page.NextAfter)}
	for _, e := range page.Entries {
		out.Entries = append(out.Entries, toAuditEntry(e))
	}
	return http.StatusOK, out, nil
}

type wireAuditEntry struct {
	ID           int64          `json:"id"`
	At           string         `json:"at"`
	Principal    string         `json:"principal"`
	KeyID        *string        `json:"key_id"`
	OnBehalfOf   *string        `json:"on_behalf_of"`
	AgentSession *string        `json:"agent_session"`
	Action       string         `json:"action"`
	Target       string         `json:"target"`
	Result       string         `json:"result"`
	ErrorCode    *string        `json:"error_code"`
	IdemKey      *string        `json:"idem_key"`
	Detail       map[string]any `json:"detail"`
	PrevHash     string         `json:"prev_hash"`
	Hash         string         `json:"hash"`
}

type wireAuditList struct {
	Entries   []wireAuditEntry `json:"entries"`
	NextAfter *int64           `json:"next_after"`
}

func auditResultStr(r core.AuditResult) string {
	switch r {
	case core.AuditOK:
		return "ok"
	case core.AuditDenied:
		return "denied"
	case core.AuditUnchanged:
		return "unchanged"
	}
	return ""
}

func toAuditEntry(e core.AuditEntry) wireAuditEntry {
	return wireAuditEntry{
		ID:           e.ID,
		At:           auditTime(e.At),
		Principal:    e.Principal,
		KeyID:        strPtr(e.KeyID),
		OnBehalfOf:   strPtr(e.OnBehalfOf),
		AgentSession: strPtr(e.AgentSession),
		Action:       e.Action,
		Target:       e.Target,
		Result:       auditResultStr(e.Result),
		ErrorCode:    strPtr(e.ErrorCode),
		IdemKey:      strPtr(e.IdemKey),
		Detail:       e.Detail,
		PrevHash:     hashStr(e.PrevHash), // the first entry's is 32 zero bytes
		Hash:         hashStr(e.Hash),
	}
}

type verifyReq struct {
	AuditOnly bool  `json:"audit_only"`
	FromID    int64 `json:"from_id"`
}

func (rc *reqCtx) verifyAudit() (int, any, error) {
	var req verifyReq
	if len(rc.body) > 0 {
		if err := unmarshal(rc.body, &req); err != nil {
			return 0, nil, err
		}
	}
	if req.FromID < 0 {
		return 0, nil, badArg("from_id must be 0 or more")
	}
	rep, err := rc.s.core.VerifyAudit(rc.r.Context(), rc.caller, core.VerifyOptions{AuditOnly: req.AuditOnly, FromID: req.FromID})
	if err != nil {
		return 0, nil, err
	}
	out := wireVerifyReport{OK: rep.OK, AuditChecked: rep.AuditChecked, Lines: make([]wireLineVerify, 0, len(rep.Lines))}
	for _, l := range rep.Lines {
		out.Lines = append(out.Lines, wireLineVerify{Ref: l.Ref, Checked: l.Checked, OK: l.OK})
	}
	if f := rep.FirstFailure; f != nil {
		out.FirstFailure = &wireVerifyFailure{Chain: f.Chain, ID: f.ID, At: timeOmit(f.At), Action: f.Action, Problem: string(f.Problem)}
	}
	return http.StatusOK, out, nil
}

type wireLineVerify struct {
	Ref     string `json:"ref"`
	Checked int64  `json:"checked"`
	OK      bool   `json:"ok"`
}

type wireVerifyFailure struct {
	Chain   string  `json:"chain"`
	ID      int64   `json:"id"`
	At      *string `json:"at,omitempty"`
	Action  string  `json:"action,omitempty"`
	Problem string  `json:"problem"`
}

type wireVerifyReport struct {
	OK           bool               `json:"ok"`
	AuditChecked int64              `json:"audit_checked"`
	Lines        []wireLineVerify   `json:"lines"`
	FirstFailure *wireVerifyFailure `json:"first_failure"`
}
