package api

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// fakeRetentionCore is fakeCore plus core.RetentionAdmin. pgcore does not
// implement RetentionAdmin yet (R5), so these tests stand in for it.
type fakeRetentionCore struct {
	*fakeCore
	status  func(core.Caller, string) (core.RetentionStatus, error)
	hold    func(core.Caller, core.RetentionHoldRequest) (core.RetentionStatus, error)
	release func(core.Caller, core.RetentionReleaseRequest) (core.RetentionStatus, error)
}

var _ core.RetentionAdmin = (*fakeRetentionCore)(nil)

func (f *fakeRetentionCore) RetentionStatus(_ context.Context, c core.Caller, repo string) (core.RetentionStatus, error) {
	f.record("RetentionStatus", nil)
	return f.status(c, repo)
}

func (f *fakeRetentionCore) HoldRetention(_ context.Context, c core.Caller, req core.RetentionHoldRequest) (core.RetentionStatus, error) {
	f.record("HoldRetention", req.Idem)
	return f.hold(c, req)
}

func (f *fakeRetentionCore) ReleaseRetention(_ context.Context, c core.Caller, req core.RetentionReleaseRequest) (core.RetentionStatus, error) {
	f.record("ReleaseRetention", req.Idem)
	return f.release(c, req)
}

// newRetentionHarness is newHarness with a core that has the retention
// admin surface.
func newRetentionHarness(t *testing.T) (*harness, *fakeRetentionCore) {
	h := newHarness(t)
	rc := &fakeRetentionCore{fakeCore: h.core}
	h.srv = New(Config{Core: rc, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: quiet})
	return h, rc
}

var holdUntil = t0.Add(72 * time.Hour)

func testStatus(held bool) core.RetentionStatus {
	st := core.RetentionStatus{Repo: "/kb/", Enabled: true, LastSeq: 1388, QueueDue: 3, QueueTotal: 40,
		PrunedRanges: 12, PrunedChanges: 214, ReclaimPending: 9, ReclaimPendingBytes: 4096, Reclaimed: 77}
	if held {
		u := holdUntil
		st.HoldUntil, st.HoldReason, st.ReclaimHeld = &u, "wrong rule in #140", true
	}
	return st
}

// A core without RetentionAdmin (pgcore before R5) answers all three routes
// 503 UNAVAILABLE, as for any feature the server was built without, and a
// write does not use up its Idempotency-Key.
func TestRetentionAdminOff(t *testing.T) {
	h := newHarness(t)
	if h.srv.retention != nil {
		t.Fatal("fakeCore has no RetentionAdmin; the server must not find one")
	}
	e := h.do("GET", "/api/v1/admin/retention?repo=kb", secretAdmin, "", nil).errObj(t, 503, apierr.Unavailable)
	if !strings.Contains(e["message"].(string), "retention admin is not enabled") {
		t.Fatalf("message: %v", e["message"])
	}
	h.do("POST", "/api/v1/admin/retention:hold", secretAdmin, "off-1", `{"repo":"kb","until":"2026-12-22T10:00:00Z"}`).errObj(t, 503, apierr.Unavailable)
	h.do("POST", "/api/v1/admin/retention:release", secretAdmin, "off-2", `{"repo":"kb"}`).errObj(t, 503, apierr.Unavailable)
	if _, ok := h.idem.Get(ScopeHash("user:alice", "POST", "/api/v1/admin/retention:hold", "off-1")); ok {
		t.Fatal("an unavailable feature must not consume the Idempotency-Key")
	}
}

func TestRetentionStatus(t *testing.T) {
	h, rc := newRetentionHarness(t)
	spec := loadSpec(t)
	schema := specSchema(t, spec, "RetentionStatus")
	var gotRepo string
	var gotCaller core.Caller
	held := false
	rc.status = func(c core.Caller, repo string) (core.RetentionStatus, error) {
		gotCaller, gotRepo = c, repo
		return testStatus(held), nil
	}

	r := h.do("GET", "/api/v1/admin/retention?repo=kb", secretAdmin, "", nil)
	if r.status != 200 || gotRepo != "kb" || gotCaller.Principal != "user:alice" {
		t.Fatalf("status: %d %s (repo %q)", r.status, r.body, gotRepo)
	}
	m := r.json(t)
	checkShape(t, spec, schema, m, "RetentionStatus")
	want := map[string]any{"repo": "/kb/", "enabled": true, "hold_until": nil, "hold_reason": nil, "reclaim_held": false,
		"last_seq": 1388.0, "queue_due": 3.0, "queue_total": 40.0, "pruned_ranges": 12.0, "pruned_changes": 214.0,
		"reclaim_pending": 9.0, "reclaim_pending_bytes": 4096.0, "reclaimed": 77.0}
	if !reflect.DeepEqual(m, want) {
		t.Fatalf("not held:\n got %v\nwant %v", m, want)
	}

	held = true
	m = h.do("GET", "/api/v1/admin/retention?repo=kb", secretAdmin, "", nil).json(t)
	checkShape(t, spec, schema, m, "RetentionStatus")
	if m["hold_until"] != "2026-12-22T10:00:00Z" || m["hold_reason"] != "wrong rule in #140" || m["reclaim_held"] != true {
		t.Fatalf("held: %v", m)
	}

	// A reason left over after the hold ended is not sent; an empty repo
	// prefix from core falls back to /<repo>/.
	rc.status = func(core.Caller, string) (core.RetentionStatus, error) {
		return core.RetentionStatus{HoldReason: "old", ReclaimHeld: true}, nil
	}
	m = h.do("GET", "/api/v1/admin/retention?repo=kb", secretAdmin, "", nil).json(t)
	if m["hold_reason"] != nil || m["hold_until"] != nil || m["repo"] != "/kb/" || m["reclaim_held"] != true {
		t.Fatalf("ended hold: %v", m)
	}
}

func TestRetentionStatusRefused(t *testing.T) {
	h, rc := newRetentionHarness(t)
	rc.status = func(core.Caller, string) (core.RetentionStatus, error) { return testStatus(false), nil }

	// Refused before core: bad parameters and keys without admin.
	for _, c := range []struct {
		name, query, secret string
		status              int
		code                apierr.Code
	}{
		{"no repo", "", secretAdmin, 400, apierr.InvalidArgument},
		{"empty repo", "?repo=", secretAdmin, 400, apierr.InvalidArgument},
		{"repo with slashes", "?repo=/kb/", secretAdmin, 400, apierr.InvalidArgument},
		{"upper case repo", "?repo=KB", secretAdmin, 400, apierr.InvalidArgument},
		{"repo too long", "?repo=" + strings.Repeat("a", 64), secretAdmin, 400, apierr.InvalidArgument},
		{"no key", "?repo=kb", "", 401, apierr.Unauthenticated},
		{"expired key", "?repo=kb", secretExpired, 401, apierr.KeyExpired},
		{"read-only key", "?repo=kb", secretReadOnly, 403, apierr.OpForbidden},
		{"write key", "?repo=kb", secretWriter, 403, apierr.OpForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := h.do("GET", "/api/v1/admin/retention"+c.query, c.secret, "", nil).errObj(t, c.status, c.code)
			if c.code == apierr.OpForbidden {
				if d := e["details"].(map[string]any); d["need"] != "admin" {
					t.Fatalf("details: %v", d)
				}
			}
		})
	}
	noCall(t, h, "RetentionStatus")

	// Core's errors keep their code, status and details.
	for _, c := range []struct {
		name   string
		err    error
		status int
		code   apierr.Code
	}{
		{"unknown repo", &core.Error{Code: apierr.NotFound, Message: "no repo kb"}, 404, apierr.NotFound},
		{"key paths do not cover the repo", &core.Error{Code: apierr.PathForbidden, Message: "the key does not cover /kb/",
			Details: &core.PathForbiddenDetails{Path: "/kb/", Need: core.OpAdmin, KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C",
				KeyPaths: []string{"/kb/docs/"}, KeyOps: []core.Op{core.OpAdmin}}}, 403, apierr.PathForbidden},
		{"rate limited", &core.Error{Code: apierr.RateLimited, Message: "slow down"}, 429, apierr.RateLimited},
		{"unavailable", &core.Error{Code: apierr.Unavailable, Message: "pg is down"}, 503, apierr.Unavailable},
		{"plain error", errors.New("pq: relation retention_queue does not exist"), 500, apierr.Internal},
	} {
		t.Run(c.name, func(t *testing.T) {
			rc.status = func(core.Caller, string) (core.RetentionStatus, error) { return core.RetentionStatus{}, c.err }
			r := h.do("GET", "/api/v1/admin/retention?repo=kb", secretAdmin, "", nil)
			e := r.errObj(t, c.status, c.code)
			switch c.code {
			case apierr.PathForbidden:
				if d := e["details"].(map[string]any); d["path"] != "/kb/" || d["need"] != "admin" || d["key_paths"].([]any)[0] != "/kb/docs/" {
					t.Fatalf("details: %v", d)
				}
			case apierr.Internal:
				if e["message"] != "internal error" || strings.Contains(string(r.body), "retention_queue") {
					t.Fatalf("cause leaked: %s", r.body)
				}
			}
		})
	}
}

func TestRetentionHold(t *testing.T) {
	h, rc := newRetentionHarness(t)
	spec := loadSpec(t)
	var got core.RetentionHoldRequest
	var gotCaller core.Caller
	rc.hold = func(c core.Caller, req core.RetentionHoldRequest) (core.RetentionStatus, error) {
		gotCaller, got = c, req
		return testStatus(true), nil
	}
	body := map[string]any{"repo": "kb", "until": "2026-12-22T18:00:00+08:00", "reason": "wrong rule in #140"}
	r := writeTwice(t, h, "HoldRetention", "POST", "/api/v1/admin/retention:hold", secretAdmin, "hold-1", body, 200)
	if got.Repo != "kb" || !got.Until.Equal(holdUntil) || got.Reason != "wrong rule in #140" || got.Idem == nil ||
		got.Idem.Key != "hold-1" || gotCaller.Principal != "user:alice" {
		t.Fatalf("core got %+v (caller %s)", got, gotCaller.Principal)
	}
	m := r.json(t)
	checkShape(t, spec, specSchema(t, spec, "RetentionStatus"), m, "RetentionStatus")
	if m["hold_until"] != "2026-12-22T10:00:00Z" || m["hold_reason"] != "wrong rule in #140" || m["repo"] != "/kb/" {
		t.Fatalf("reply: %v", m)
	}

	// No reason is fine; fractional seconds parse.
	r = h.do("POST", "/api/v1/admin/retention:hold", secretAdmin, "hold-2", `{"repo":"kb","until":"2026-12-22T10:00:00.5Z"}`)
	if r.status != 200 || got.Reason != "" || !got.Until.Equal(holdUntil.Add(500*time.Millisecond)) {
		t.Fatalf("no reason: %d %s %+v", r.status, r.body, got)
	}

	// The same key with another body is IDEM_KEY_REUSED.
	h.do("POST", "/api/v1/admin/retention:hold", secretAdmin, "hold-1", `{"repo":"kb","until":"2026-12-23T10:00:00Z"}`).
		errObj(t, 422, apierr.IdemKeyReused)
}

func TestRetentionHoldRefused(t *testing.T) {
	h, rc := newRetentionHarness(t)
	rc.hold = func(core.Caller, core.RetentionHoldRequest) (core.RetentionStatus, error) {
		return testStatus(true), nil
	}
	const until = `"until":"2026-12-22T10:00:00Z"`
	long := strings.Repeat("é", MaxRetentionHoldReason+1)

	for _, c := range []struct {
		name, secret, key, body string
		status                  int
		code                    apierr.Code
	}{
		{"no Idempotency-Key", secretAdmin, "", `{"repo":"kb",` + until + `}`, 400, apierr.IdemKeyRequired},
		{"no body", secretAdmin, "h1", ``, 400, apierr.InvalidArgument},
		{"not JSON", secretAdmin, "h2", `{"repo":`, 400, apierr.InvalidArgument},
		{"no repo", secretAdmin, "h3", `{` + until + `}`, 400, apierr.InvalidArgument},
		{"bad repo", secretAdmin, "h4", `{"repo":"/kb/",` + until + `}`, 400, apierr.InvalidArgument},
		{"repo not a string", secretAdmin, "h5", `{"repo":7,` + until + `}`, 400, apierr.InvalidArgument},
		{"no until", secretAdmin, "h6", `{"repo":"kb"}`, 400, apierr.InvalidArgument},
		{"empty until", secretAdmin, "h7", `{"repo":"kb","until":""}`, 400, apierr.InvalidArgument},
		{"until without zone", secretAdmin, "h8", `{"repo":"kb","until":"2026-12-22T10:00:00"}`, 400, apierr.InvalidArgument},
		{"until a date", secretAdmin, "h9", `{"repo":"kb","until":"2026-12-22"}`, 400, apierr.InvalidArgument},
		{"until a number", secretAdmin, "h10", `{"repo":"kb","until":1767000000}`, 400, apierr.InvalidArgument},
		{"reason too long", secretAdmin, "h11", `{"repo":"kb",` + until + `,"reason":"` + long + `"}`, 400, apierr.InvalidArgument},
		{"write key", secretWriter, "h12", `{"repo":"kb",` + until + `}`, 403, apierr.OpForbidden},
		{"expired key", secretExpired, "h13", `{"repo":"kb",` + until + `}`, 401, apierr.KeyExpired},
	} {
		t.Run(c.name, func(t *testing.T) {
			h.do("POST", "/api/v1/admin/retention:hold", c.secret, c.key, c.body).errObj(t, c.status, c.code)
		})
	}
	noCall(t, h, "HoldRetention")

	// A 400 found while parsing consumes no key: the same key works for the
	// corrected request.
	r := h.do("POST", "/api/v1/admin/retention:hold", secretAdmin, "h6", `{"repo":"kb",`+until+`}`)
	if r.status != 200 || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("retry after 400: %d %s", r.status, r.body)
	}
	// 500 characters (not bytes) is the limit.
	r = h.do("POST", "/api/v1/admin/retention:hold", secretAdmin, "h14", `{"repo":"kb",`+until+`,"reason":"`+long[2:]+`"}`)
	if r.status != 200 {
		t.Fatalf("500 characters: %d %s", r.status, r.body)
	}

	// Core's checks: until not in the future or beyond HUM_RETENTION_MAX_HOLD,
	// unknown repo, key paths not covering the repo. The error reply is final
	// and is replayed.
	for i, c := range []struct {
		name   string
		err    error
		status int
		code   apierr.Code
	}{
		{"until in the past", &core.Error{Code: apierr.InvalidArgument, Message: "until must be later than now"}, 400, apierr.InvalidArgument},
		{"until beyond max hold", &core.Error{Code: apierr.InvalidArgument, Message: "until is more than 30 days ahead"}, 400, apierr.InvalidArgument},
		{"unknown repo", &core.Error{Code: apierr.NotFound, Message: "no repo kb"}, 404, apierr.NotFound},
		{"key paths", &core.Error{Code: apierr.PathForbidden, Message: "the key does not cover /kb/",
			Details: &core.PathForbiddenDetails{Path: "/kb/", Need: core.OpAdmin}}, 403, apierr.PathForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			rc.hold = func(core.Caller, core.RetentionHoldRequest) (core.RetentionStatus, error) {
				return core.RetentionStatus{}, c.err
			}
			key := "core-" + string(rune('a'+i))
			r1 := h.do("POST", "/api/v1/admin/retention:hold", secretAdmin, key, `{"repo":"kb",`+until+`}`)
			r1.errObj(t, c.status, c.code)
			r2 := h.do("POST", "/api/v1/admin/retention:hold", secretAdmin, key, `{"repo":"kb",`+until+`}`)
			if r2.status != c.status || r2.header.Get("Idempotent-Replayed") != "true" {
				t.Fatalf("replay: %d %v %s", r2.status, r2.header, r2.body)
			}
		})
	}

	// UNAVAILABLE is not final: the key is released and a retry runs again.
	n := h.core.count("HoldRetention")
	rc.hold = func(core.Caller, core.RetentionHoldRequest) (core.RetentionStatus, error) {
		return core.RetentionStatus{}, &core.Error{Code: apierr.Unavailable, Message: "pg is down"}
	}
	r = h.do("POST", "/api/v1/admin/retention:hold", secretAdmin, "retry", `{"repo":"kb",`+until+`}`)
	r.errObj(t, 503, apierr.Unavailable)
	if r.header.Get("Retry-After") == "" {
		t.Fatal("503 without Retry-After")
	}
	rc.hold = func(core.Caller, core.RetentionHoldRequest) (core.RetentionStatus, error) {
		return testStatus(true), nil
	}
	if r = h.do("POST", "/api/v1/admin/retention:hold", secretAdmin, "retry", `{"repo":"kb",`+until+`}`); r.status != 200 ||
		h.core.count("HoldRetention") != n+2 {
		t.Fatalf("retry after 503: %d %s", r.status, r.body)
	}
}

func TestRetentionRelease(t *testing.T) {
	h, rc := newRetentionHarness(t)
	var got core.RetentionReleaseRequest
	rc.release = func(_ core.Caller, req core.RetentionReleaseRequest) (core.RetentionStatus, error) {
		got = req
		return testStatus(false), nil
	}
	r := writeTwice(t, h, "ReleaseRetention", "POST", "/api/v1/admin/retention:release", secretAdmin, "rel-1", map[string]any{"repo": "kb"}, 200)
	if got.Repo != "kb" || got.Idem == nil || got.Idem.Key != "rel-1" {
		t.Fatalf("core got %+v", got)
	}
	spec := loadSpec(t)
	m := r.json(t)
	checkShape(t, spec, specSchema(t, spec, "RetentionStatus"), m, "RetentionStatus")
	if m["hold_until"] != nil || m["hold_reason"] != nil {
		t.Fatalf("released: %v", m)
	}

	n := h.core.count("ReleaseRetention")
	for _, c := range []struct {
		name, secret, key, body string
		status                  int
		code                    apierr.Code
	}{
		{"no Idempotency-Key", secretAdmin, "", `{"repo":"kb"}`, 400, apierr.IdemKeyRequired},
		{"no body", secretAdmin, "r1", ``, 400, apierr.InvalidArgument},
		{"no repo", secretAdmin, "r2", `{}`, 400, apierr.InvalidArgument},
		{"bad repo", secretAdmin, "r3", `{"repo":"a/b"}`, 400, apierr.InvalidArgument},
		{"read key", secretReadOnly, "r4", `{"repo":"kb"}`, 403, apierr.OpForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			h.do("POST", "/api/v1/admin/retention:release", c.secret, c.key, c.body).errObj(t, c.status, c.code)
		})
	}
	if h.core.count("ReleaseRetention") != n {
		t.Fatal("refused requests reached core")
	}
	rc.release = func(core.Caller, core.RetentionReleaseRequest) (core.RetentionStatus, error) {
		return core.RetentionStatus{}, &core.Error{Code: apierr.NotFound, Message: "no repo kb"}
	}
	h.do("POST", "/api/v1/admin/retention:release", secretAdmin, "r5", `{"repo":"kb"}`).errObj(t, 404, apierr.NotFound)
}

// VERSION_PRUNED on main points at the oldest kept version; on a closed
// draft's revision (no pruned range, D42) only path and version are sent and
// next points at the draft and the history; a draft write points at sync.
func TestVersionPrunedNext(t *testing.T) {
	h := newHarness(t)
	spec := loadSpec(t)
	schema := specSchema(t, spec, "VersionPrunedDetails")
	h.core.readFiles = func(_ core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		d := &core.VersionPrunedDetails{Path: "/kb/x.json", Version: req.Version}
		if strings.HasPrefix(req.Version, "main@") {
			d.Pruned = core.PrunedRange{From: "main@1003", To: "main@1388", Changes: 214, FirstAt: t0, LastAt: t0.Add(time.Hour)}
			d.OldestKept = "main@1388"
			d.Rule = core.RetentionRuleRef{Repo: "/kb/", Pattern: "*.json", KeepVersions: 5}
		}
		return core.ReadFilesResult{Version: core.ResolvedVersion{Ref: "main", Seq: 1}, Files: []core.FileResult{{Path: "/kb/x.json", Exists: true, Pruned: d}}}, nil
	}
	nextOf := func(e map[string]any) []string {
		var out []string
		for _, n := range e["next"].([]any) {
			out = append(out, n.(string))
		}
		return out
	}

	e := h.do("GET", "/api/v1/files?path=/kb/x.json&ref=main@1200", secretAdmin, "", nil).errObj(t, 410, apierr.VersionPruned)
	checkShape(t, spec, schema, e["details"], "VersionPrunedDetails")
	if n := nextOf(e); !reflect.DeepEqual(n, []string{"hum cat /kb/x.json --ref main@1388", "hum log /kb/x.json"}) {
		t.Fatalf("main next: %v", n)
	}

	e = h.do("GET", "/api/v1/files?path=/kb/x.json&ref=draft/"+draftID+"@r3", secretAdmin, "", nil).errObj(t, 410, apierr.VersionPruned)
	d := e["details"].(map[string]any)
	checkShape(t, spec, schema, d, "VersionPrunedDetails")
	if keys := sortedKeys(d); !reflect.DeepEqual(keys, []string{"path", "version"}) {
		t.Fatalf("revision details: %v", d)
	}
	if n := nextOf(e); !reflect.DeepEqual(n, []string{"hum draft show " + draftID, "hum log /kb/x.json"}) {
		t.Fatalf("revision next: %v", n)
	}

	// A draft write whose base view has the path pruned (a draft opened on an
	// old base while the job ran).
	h.core.writeChanges = func(core.Caller, core.WriteChangesRequest) (core.WriteChangesResult, error) {
		return core.WriteChangesResult{}, &core.Error{Code: apierr.VersionPruned, Message: "/kb/x.json at main@1200 was pruned",
			Details: &core.VersionPrunedDetails{Path: "/kb/x.json", Version: "main@1200",
				Pruned: core.PrunedRange{From: "main@1003", To: "main@1388", Changes: 214}, OldestKept: "main@1388"}}
	}
	body := map[string]any{"expected_rev": 1, "changes": []map[string]any{{"path": "/kb/x.json", "op": "delete", "base_blob": hashStr(hashOf(1))}}}
	e = h.do("POST", "/api/v1/drafts/"+draftID+"/changes", secretAdmin, "w1", body).errObj(t, 410, apierr.VersionPruned)
	if n := nextOf(e); !reflect.DeepEqual(n, []string{"hum sync " + draftID}) {
		t.Fatalf("draft write next: %v", n)
	}

	// A copy whose source is pruned from the draft's base view goes through
	// the same route and gets the same next.
	body = map[string]any{"expected_rev": 1, "changes": []map[string]any{{"path": "/kb/y.json", "op": "add",
		"copy_from": map[string]any{"path": "/kb/x.json", "version": "main@1200"}}}}
	e = h.do("POST", "/api/v1/drafts/"+draftID+"/changes", secretAdmin, "w2", body).errObj(t, 410, apierr.VersionPruned)
	if n := nextOf(e); !reflect.DeepEqual(n, []string{"hum sync " + draftID}) {
		t.Fatalf("copy source next: %v", n)
	}

	// Other routes under /drafts/{id} are not draft writes: a 410 from GET
	// /drafts/{id}/diff keeps the read defaults, not "hum sync".
	h.core.draftDiff = func(core.Caller, core.DraftDiffRequest) (core.DiffResult, error) {
		return core.DiffResult{}, &core.Error{Code: apierr.VersionPruned, Message: "/kb/x.json at main@1200 was pruned",
			Details: &core.VersionPrunedDetails{Path: "/kb/x.json", Version: "main@1200",
				Pruned: core.PrunedRange{From: "main@1003", To: "main@1388", Changes: 214}, OldestKept: "main@1388"}}
	}
	e = h.do("GET", "/api/v1/drafts/"+draftID+"/diff", secretAdmin, "", nil).errObj(t, 410, apierr.VersionPruned)
	if n := nextOf(e); !reflect.DeepEqual(n, []string{"hum cat /kb/x.json --ref main@1388", "hum log /kb/x.json"}) {
		t.Fatalf("draft diff next: %v", n)
	}

	// next core sets itself wins over the defaults.
	ce := toCoreError(&core.Error{Code: apierr.VersionPruned, Message: "x", Next: []string{"hum help"},
		Details: &core.VersionPrunedDetails{Path: "/kb/x.json", Version: "draft/" + draftID}})
	if _, env := renderError(ce, errorContext{}); !reflect.DeepEqual(env.Error.Next, []string{"hum help"}) {
		t.Fatalf("core next: %v", env.Error.Next)
	}
	// No oldest_kept and no draft: only the history.
	_, env := renderError(&core.Error{Code: apierr.VersionPruned, Message: "x",
		Details: &core.VersionPrunedDetails{Path: "/kb/x.json", Version: "main@3"}}, errorContext{})
	if !reflect.DeepEqual(env.Error.Next, []string{"hum log /kb/x.json"}) {
		t.Fatalf("no oldest_kept next: %v", env.Error.Next)
	}
}

// retention.pruned is an accepted type in GET /events and webhooks, and its
// data passes through as the outbox stored it (RetentionPrunedData).
func TestRetentionPrunedEvent(t *testing.T) {
	h, ff := newFeatureHarness(t)
	spec := loadSpec(t)
	data := `{"repo":"/kb/","rule_set_seq":1001,"path_count":2,"version_count":7,"bytes":4096,"from_seq":1003,"to_seq":1388,` +
		`"files":["/kb/topics/a/state/x.json","/kb/topics/b/state/y.json"],"files_truncated":false}`
	var got EventQuery
	ff.listEvents = func(_ core.Caller, q EventQuery) (EventPage, error) {
		got = q
		return EventPage{Events: []Event{{ID: 9, Type: core.EventRetentionPruned, Schema: 1, At: t0,
			Actor: json.RawMessage(`{"principal":"app:humd","on_behalf":null,"key_id":null,"session":null,"runtime":null,"model":null,"ticket":null}`),
			Data:  json.RawMessage(data)}}}, nil
	}
	r := h.do("GET", "/api/v1/events?types=retention.pruned", secretReadOnly, "", nil)
	if r.status != 200 || len(got.Types) != 1 || got.Types[0] != core.EventRetentionPruned {
		t.Fatalf("events: %d %s", r.status, r.body)
	}
	e := r.json(t)["events"].([]any)[0].(map[string]any)
	checkShape(t, spec, specSchema(t, spec, "Event"), e, "Event")
	checkShape(t, spec, specSchema(t, spec, "RetentionPrunedData"), e["data"], "RetentionPrunedData")
	if e["type"] != "retention.pruned" || e["data"].(map[string]any)["version_count"] != 7.0 {
		t.Fatalf("event: %v", e)
	}
	ff.createHook = func(_ core.Caller, req CreateWebhookRequest) (CreatedWebhook, error) {
		return CreatedWebhook{Webhook: Webhook{HookID: hookID, URL: req.URL, Types: req.Types, State: WebhookActive, CreatedAt: t0}, Secret: "s"}, nil
	}
	if r = h.do("POST", "/api/v1/webhooks", secretAdmin, "wh", `{"url":"https://ci.example/h","types":["retention.pruned"]}`); r.status != 201 {
		t.Fatalf("webhook: %d %s", r.status, r.body)
	}
}
