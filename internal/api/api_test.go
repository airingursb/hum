package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

const draftID = "d_01JFR2K9Q8AB3CD4EF5GH6JK7M"

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type harness struct {
	t     *testing.T
	core  *fakeCore
	idem  *MemIdemStore
	now   time.Time
	nowMu sync.Mutex
	srv   *Server
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, core: newFakeCore(), now: t0}
	clock := func() time.Time { h.nowMu.Lock(); defer h.nowMu.Unlock(); return h.now }
	h.idem = NewMemIdemStore(clock)
	h.srv = New(Config{Core: h.core, Idem: h.idem, Version: "0.1.0-test", Now: clock, Logger: quiet})
	return h
}

func (h *harness) advance(d time.Duration) {
	h.nowMu.Lock()
	defer h.nowMu.Unlock()
	h.now = h.now.Add(d)
}

type resp struct {
	status int
	header http.Header
	body   []byte
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("body is not JSON: %v\n%s", err, r.body)
	}
	return m
}

// errObj returns the "error" object and checks the 9.7 shape.
func (r resp) errObj(t *testing.T, wantStatus int, wantCode apierr.Code) map[string]any {
	t.Helper()
	if r.status != wantStatus {
		t.Fatalf("status %d, want %d; body %s", r.status, wantStatus, r.body)
	}
	m := r.json(t)
	e, ok := m["error"].(map[string]any)
	if !ok || len(m) != 1 {
		t.Fatalf("want {\"error\":{...}} only, got %s", r.body)
	}
	for _, k := range []string{"code", "message", "next", "details", "request_id", "retryable"} {
		if _, ok := e[k]; !ok {
			t.Fatalf("error object lacks %q: %s", k, r.body)
		}
	}
	if e["code"] != string(wantCode) {
		t.Fatalf("code %v, want %s", e["code"], wantCode)
	}
	if _, ok := e["details"].(map[string]any); !ok {
		t.Fatalf("details must be an object: %s", r.body)
	}
	if next, ok := e["next"].([]any); !ok || len(next) == 0 {
		t.Fatalf("next must be a non-empty array: %s", r.body)
	}
	if e["request_id"] != r.header.Get("X-Request-Id") || e["request_id"] == "" {
		t.Fatalf("request_id %v does not match X-Request-Id %q", e["request_id"], r.header.Get("X-Request-Id"))
	}
	if e["retryable"] != apierr.Specs[wantCode].Retryable {
		t.Fatalf("retryable %v, want %v", e["retryable"], apierr.Specs[wantCode].Retryable)
	}
	return e
}

func (h *harness) do(method, target, secret, idemKey string, body any, hdr ...string) resp {
	h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		j, err := json.Marshal(b)
		if err != nil {
			h.t.Fatal(err)
		}
		rd = bytes.NewReader(j)
	}
	req := httptest.NewRequest(method, target, rd)
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	return resp{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
}

func hashOf(b byte) core.Hash {
	var h core.Hash
	for i := range h {
		h[i] = b
	}
	return h
}

// ---------- health, request ids, routing ----------

func TestHealthNoAuth(t *testing.T) {
	h := newHarness(t)
	r := h.do("GET", "/healthz", "", "", nil)
	if r.status != 200 || r.json(t)["status"] != "ok" {
		t.Fatalf("healthz: %d %s", r.status, r.body)
	}
	if r.header.Get("Hum-Server-Version") != "0.1.0-test" || !strings.HasPrefix(r.header.Get("X-Request-Id"), "req_") {
		t.Fatalf("headers: %v", r.header)
	}
	r = h.do("GET", "/readyz", "", "", nil)
	if r.status != 200 {
		t.Fatalf("readyz: %d %s", r.status, r.body)
	}
}

func TestReadyzDown(t *testing.T) {
	h := newHarness(t)
	h.srv = New(Config{Core: h.core, MemoryIdem: true, Logger: quiet, PingDB: func(context.Context) error { return io.EOF }})
	r := h.do("GET", "/readyz", "", "", nil)
	r.errObj(t, 503, apierr.Unavailable)
}

func TestRequestIDEchoed(t *testing.T) {
	h := newHarness(t)
	r := h.do("GET", "/api/v1/refs", "", "", nil, "X-Request-Id", "req_client-1")
	if r.header.Get("X-Request-Id") != "req_client-1" {
		t.Fatalf("X-Request-Id %q", r.header.Get("X-Request-Id"))
	}
	e := r.errObj(t, 401, apierr.Unauthenticated)
	if e["request_id"] != "req_client-1" {
		t.Fatalf("request_id %v", e["request_id"])
	}
	// Unsafe ids are replaced.
	r = h.do("GET", "/api/v1/refs", "", "", nil, "X-Request-Id", "bad id\n")
	if id := r.header.Get("X-Request-Id"); !strings.HasPrefix(id, "req_") || len(id) != 30 {
		t.Fatalf("generated id %q", id)
	}
}

func TestUnknownRoute(t *testing.T) {
	h := newHarness(t)
	h.do("GET", "/api/v1/nope", "", "", nil).errObj(t, 401, apierr.Unauthenticated)
	h.do("GET", "/api/v1/nope", secretAdmin, "", nil).errObj(t, 404, apierr.NotFound)
	h.do("PUT", "/api/v1/refs", secretAdmin, "", nil).errObj(t, 404, apierr.NotFound)
	h.do("GET", "/", "", "", nil).errObj(t, 404, apierr.NotFound)
}

// ---------- auth ----------

func TestAuthFailures(t *testing.T) {
	h := newHarness(t)
	tests := []struct {
		name   string
		header string
		want   apierr.Code
	}{
		{"missing", "", apierr.Unauthenticated},
		{"not bearer", "Basic dXNlcjpwYXNz", apierr.Unauthenticated},
		{"malformed secret", "Bearer hum_short", apierr.Unauthenticated},
		{"unknown key", "Bearer " + secretUnknown, apierr.Unauthenticated},
		{"expired key", "Bearer " + secretExpired, apierr.KeyExpired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := h.do("GET", "/api/v1/whoami", "", "", nil, "Authorization", tt.header)
			e := r.errObj(t, 401, tt.want)
			if tt.want == apierr.Unauthenticated && e["next"].([]any)[0] != "export HUM_KEY=<key>" {
				t.Fatalf("default next not used: %v", e["next"])
			}
		})
	}
	if h.core.count("GetKey") != 0 {
		t.Fatal("core called after failed auth")
	}
}

func TestWhoami(t *testing.T) {
	h := newHarness(t)
	r := h.do("GET", "/api/v1/whoami", secretReadOnly, "", nil)
	if r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	m := r.json(t)
	if m["key_id"] != callers[secretReadOnly].KeyID || m["kind"] != "person" || m["can_merge"] != false ||
		m["created_at"] != "2026-12-19T10:00:00Z" || m["parent_key_id"] != nil {
		t.Fatalf("whoami: %s", r.body)
	}
	if strings.Contains(string(r.body), "hum_") {
		t.Fatal("whoami must not contain a secret")
	}
}

func TestOpForbidden(t *testing.T) {
	h := newHarness(t)
	r := h.do("POST", "/api/v1/drafts", secretReadOnly, "k1", map[string]any{"title": "x", "paths": []string{"/hum/docs/"}})
	e := r.errObj(t, 403, apierr.OpForbidden)
	d := e["details"].(map[string]any)
	if d["need"] != "write" || d["key_id"] != callers[secretReadOnly].KeyID ||
		d["key_paths"].([]any)[0] != "/hum/docs/" || d["key_ops"].([]any)[0] != "read" {
		t.Fatalf("details: %v", d)
	}
	if _, ok := d["path"]; ok {
		t.Fatalf("op check has no path: %v", d)
	}
	if h.core.count("OpenDraft") != 0 {
		t.Fatal("core called despite missing op")
	}
}

func TestMergeNotAllowed(t *testing.T) {
	h := newHarness(t)
	r := h.do("POST", "/api/v1/drafts/"+draftID+"/merge", secretWriter, "k1", map[string]any{"rev": 1})
	e := r.errObj(t, 403, apierr.MergeNotAllowed)
	// <draft> and <rev>-style placeholders: the draft id is filled from the URL.
	if next := e["next"].([]any)[0].(string); !strings.Contains(next, draftID) {
		t.Fatalf("next not filled: %q", next)
	}
	if h.core.count("Merge") != 0 {
		t.Fatal("core called")
	}
}

// ---------- errors from core ----------

func TestCoreErrorRendering(t *testing.T) {
	h := newHarness(t)
	h.core.writeChanges = func(c core.Caller, req core.WriteChangesRequest) (core.WriteChangesResult, error) {
		return core.WriteChangesResult{}, &core.Error{
			Code:    apierr.PathForbidden,
			Message: "key " + c.KeyID + " cannot write /hum/cmd/humd/main.go",
			Details: &core.PathForbiddenDetails{Path: "/hum/cmd/humd/main.go", Need: core.OpWrite, KeyID: c.KeyID, KeyPaths: c.Paths},
			Cause:   io.ErrUnexpectedEOF,
		}
	}
	body := map[string]any{"expected_rev": 0, "changes": []map[string]any{{"path": "/hum/cmd/humd/main.go", "op": "delete", "base_blob": hashStr(hashOf(1))}}}
	r := h.do("POST", "/api/v1/drafts/"+draftID+"/changes", secretWriter, "k1", body)
	e := r.errObj(t, 403, apierr.PathForbidden)
	d := e["details"].(map[string]any)
	if d["path"] != "/hum/cmd/humd/main.go" || d["need"] != "write" || d["key_paths"].([]any)[0] != "/hum/" {
		t.Fatalf("details: %v", d)
	}
	if strings.Contains(string(r.body), "unexpected EOF") {
		t.Fatal("cause leaked")
	}

	// A plain Go error is INTERNAL with a generic message, and retryable.
	h.core.writeChanges = func(core.Caller, core.WriteChangesRequest) (core.WriteChangesResult, error) {
		return core.WriteChangesResult{}, io.ErrUnexpectedEOF
	}
	r = h.do("POST", "/api/v1/drafts/"+draftID+"/changes", secretWriter, "k2", body)
	e = r.errObj(t, 500, apierr.Internal)
	if e["message"] != "internal error" {
		t.Fatalf("message %v", e["message"])
	}
}

func TestMergeConflictDetails(t *testing.T) {
	h := newHarness(t)
	base, target, draft := hashOf(1), hashOf(2), hashOf(3)
	h.core.merge = func(core.Caller, core.MergeRequest) (core.MergeResult, error) {
		return core.MergeResult{}, &core.Error{Code: apierr.MergeConflict, Message: "1 path could not be merged into main@1238",
			Details: &core.ConflictDetails{DraftID: draftID, Rev: 1, BaseSeq: 1234, Against: "main@1238", Conflicts: []core.Conflict{{
				Path: "/hum/a.go", Kind: core.ConflictBothModified, Strategy: core.StrategyText,
				Base: &base, Target: &target, Draft: &draft,
				TargetChanges: []core.TargetChange{{Seq: 1238, Author: "user:peer1"}},
				Hunks:         []core.Hunk{{BaseLines: core.LineRange{From: 31, To: 33}, TargetLines: core.LineRange{From: 31, To: 32}, DraftLines: core.LineRange{From: 31, To: 34}, Base: "b"}},
				Resolve:       []core.Take{core.TakeDraft, core.TakeTarget, core.TakeContent},
			}}}}
	}
	r := h.do("POST", "/api/v1/drafts/"+draftID+"/merge", secretAdmin, "k1", map[string]any{"rev": 1})
	e := r.errObj(t, 409, apierr.MergeConflict)
	d := e["details"].(map[string]any)
	c := d["conflicts"].([]any)[0].(map[string]any)
	if d["against"] != "main@1238" || c["kind"] != "both_modified" || c["strategy"] != "text" ||
		c["base"] != hashStr(base) || c["target_changes"].([]any)[0].(map[string]any)["author"] != "user:peer1" ||
		c["hunks"].([]any)[0].(map[string]any)["draft_lines"].(map[string]any)["to"] != float64(34) ||
		len(c["resolve"].([]any)) != 3 {
		t.Fatalf("details: %s", r.body)
	}
	if next := e["next"].([]any); next[0] != "hum conflicts "+draftID {
		t.Fatalf("next: %v", next)
	}
}

func TestPanicIsInternal(t *testing.T) {
	h := newHarness(t)
	// GetDraft unset -> nil func call panics inside the handler.
	r := h.do("GET", "/api/v1/drafts/"+draftID, secretAdmin, "", nil)
	r.errObj(t, 500, apierr.Internal)

	// A panicking write frees its idempotency key.
	r = h.do("POST", "/api/v1/drafts", secretAdmin, "kp", map[string]any{"title": "t", "paths": []string{"/hum/"}})
	r.errObj(t, 500, apierr.Internal)
	if _, ok := h.idem.Get(ScopeHash("user:alice", "POST", "/api/v1/drafts", "kp")); ok {
		t.Fatal("placeholder left after panic")
	}
}

// ---------- idempotency ----------

func openDraftOK(h *harness) {
	h.core.openDraft = func(c core.Caller, req core.OpenDraftRequest) (core.OpenDraftResult, error) {
		return core.OpenDraftResult{Draft: core.Draft{
			ID: draftID, Ref: "main", State: core.DraftOpen, Rev: 0, BaseSeq: 1234,
			Paths: req.Paths, ExpiresAt: t0.Add(core.DraftTTL),
		}}, nil
	}
}

func TestIdemKeyRequired(t *testing.T) {
	h := newHarness(t)
	openDraftOK(h)
	body := map[string]any{"title": "t", "paths": []string{"/hum/"}}
	h.do("POST", "/api/v1/drafts", secretAdmin, "", body).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("POST", "/api/v1/drafts", secretAdmin, strings.Repeat("k", 201), body).errObj(t, 400, apierr.InvalidArgument)
	if r := h.do("POST", "/api/v1/drafts", secretAdmin, strings.Repeat("k", 200), body); r.status != 201 {
		t.Fatalf("200-char key: %d %s", r.status, r.body)
	}
	// Exempt read-only POST.
	h.core.readFiles = func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error) {
		return core.ReadFilesResult{Version: core.ResolvedVersion{Kind: core.VersionRefHead, Ref: "main", Seq: 7}, Files: []core.FileResult{{Path: "/hum/a", Exists: false}}}, nil
	}
	if r := h.do("POST", "/api/v1/files:batchGet", secretAdmin, "", map[string]any{"files": []map[string]any{{"path": "/hum/a"}}}); r.status != 200 {
		t.Fatalf("batchGet without key: %d %s", r.status, r.body)
	}
	if h.core.count("OpenDraft") != 1 {
		t.Fatalf("OpenDraft calls %d", h.core.count("OpenDraft"))
	}
}

func TestIdemReplay(t *testing.T) {
	h := newHarness(t)
	openDraftOK(h)
	body := `{"title":"t","paths":["/hum/"]}`
	r1 := h.do("POST", "/api/v1/drafts", secretAdmin, "sess:1:1", body)
	if r1.status != 201 || r1.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("first: %d %v %s", r1.status, r1.header, r1.body)
	}
	// Same body with other whitespace and key order: still the same request.
	r2 := h.do("POST", "/api/v1/drafts", secretAdmin, "sess:1:1", `{ "paths": ["/hum/"], "title": "t" }`)
	if r2.status != 201 || r2.header.Get("Idempotent-Replayed") != "true" || !bytes.Equal(r1.body, r2.body) {
		t.Fatalf("replay: %d %v\n%s\n%s", r2.status, r2.header, r1.body, r2.body)
	}
	if h.core.count("OpenDraft") != 1 {
		t.Fatalf("core ran %d times", h.core.count("OpenDraft"))
	}
	// Another principal with the same key is independent (D21).
	if r := h.do("POST", "/api/v1/drafts", secretWriter, "sess:1:1", body); r.status != 201 || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("other principal: %d %v", r.status, r.header)
	}
	if h.core.count("OpenDraft") != 2 {
		t.Fatal("other principal did not run")
	}
}

func TestIdemReusedWithDifferentBody(t *testing.T) {
	h := newHarness(t)
	openDraftOK(h)
	if r := h.do("POST", "/api/v1/drafts", secretAdmin, "k", map[string]any{"title": "a", "paths": []string{"/hum/"}}); r.status != 201 {
		t.Fatal(r.status)
	}
	h.do("POST", "/api/v1/drafts", secretAdmin, "k", map[string]any{"title": "b", "paths": []string{"/hum/"}}).
		errObj(t, 422, apierr.IdemKeyReused)

	// Same key, same body, but another draft in the URL is a different request.
	h.core.merge = func(core.Caller, core.MergeRequest) (core.MergeResult, error) {
		return core.MergeResult{Ref: "main", Seq: 9, Attempts: 1}, nil
	}
	if r := h.do("POST", "/api/v1/drafts/"+draftID+"/merge", secretAdmin, "m", map[string]any{"rev": 1}); r.status != 200 {
		t.Fatal(r.status, string(r.body))
	}
	other := "d_01JFR2K9Q8AB3CD4EF5GH6JK7N"
	h.do("POST", "/api/v1/drafts/"+other+"/merge", secretAdmin, "m", map[string]any{"rev": 1}).
		errObj(t, 422, apierr.IdemKeyReused)
	if h.core.count("Merge") != 1 {
		t.Fatal("core ran for the reused key")
	}
}

func TestIdemInProgress(t *testing.T) {
	h := newHarness(t)
	entered, release := make(chan struct{}), make(chan struct{})
	h.core.openDraft = func(c core.Caller, req core.OpenDraftRequest) (core.OpenDraftResult, error) {
		close(entered)
		<-release
		return core.OpenDraftResult{Draft: core.Draft{ID: draftID, State: core.DraftOpen, ExpiresAt: t0}}, nil
	}
	body := map[string]any{"title": "t", "paths": []string{"/hum/"}}
	done := make(chan resp)
	go func() { done <- h.do("POST", "/api/v1/drafts", secretAdmin, "slow", body) }()
	<-entered
	h.advance(4 * time.Second)
	r := h.do("POST", "/api/v1/drafts", secretAdmin, "slow", body)
	r.errObj(t, 409, apierr.IdemInProgress)
	if ra := r.header.Get("Retry-After"); ra != "6" {
		t.Fatalf("Retry-After %q, want 6 (10 s lease - 4 s)", ra)
	}
	close(release)
	if first := <-done; first.status != 201 {
		t.Fatalf("first: %d %s", first.status, first.body)
	}
	if r := h.do("POST", "/api/v1/drafts", secretAdmin, "slow", body); r.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("after finish: %d %v", r.status, r.header)
	}
}

func TestIdemLeaseTakeover(t *testing.T) {
	h := newHarness(t)
	openDraftOK(h)
	body := []byte(`{"title":"t","paths":["/hum/"]}`)
	scope := ScopeHash("user:alice", "POST", "/api/v1/drafts", "dead")
	// A placeholder left by a process that died.
	_, ok, _ := h.idem.Reserve(context.Background(), IdemRecord{ScopeHash: scope, RequestSHA256: RequestHash("/api/v1/drafts", nil, body)}, core.IdempotencyLease)
	if !ok {
		t.Fatal("reserve")
	}
	h.do("POST", "/api/v1/drafts", secretAdmin, "dead", body).errObj(t, 409, apierr.IdemInProgress)
	h.advance(core.IdempotencyLease + time.Second)
	if r := h.do("POST", "/api/v1/drafts", secretAdmin, "dead", body); r.status != 201 || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("takeover: %d %v %s", r.status, r.header, r.body)
	}
}

func TestIdemNonFinalNotStored(t *testing.T) {
	h := newHarness(t)
	n := 0
	h.core.merge = func(core.Caller, core.MergeRequest) (core.MergeResult, error) {
		n++
		if n == 1 {
			return core.MergeResult{}, &core.Error{Code: apierr.RefMoved, Message: "main moved", Details: &core.RefMovedDetails{Ref: "main", Attempts: 5, HeadSeq: 99}}
		}
		return core.MergeResult{Ref: "main", Seq: 100, ChangesetHash: hashOf(9), Attempts: 2}, nil
	}
	url := "/api/v1/drafts/" + draftID + "/merge"
	e := h.do("POST", url, secretAdmin, "m", map[string]any{"rev": 1}).errObj(t, 409, apierr.RefMoved)
	if d := e["details"].(map[string]any); d["head_seq"] != float64(99) || e["retryable"] != true {
		t.Fatalf("ref moved: %v", e)
	}
	r := h.do("POST", url, secretAdmin, "m", map[string]any{"rev": 1})
	if r.status != 200 || r.header.Get("Idempotent-Replayed") != "" || r.json(t)["seq"] != float64(100) {
		t.Fatalf("retry: %d %v %s", r.status, r.header, r.body)
	}

	// A deterministic 4xx is final and replays.
	h.core.writeChanges = func(core.Caller, core.WriteChangesRequest) (core.WriteChangesResult, error) {
		return core.WriteChangesResult{}, &core.Error{Code: apierr.RevMismatch, Message: "rev", Details: &core.RevMismatchDetails{DraftID: draftID, Expected: 0, Current: 2}}
	}
	body := map[string]any{"expected_rev": 0, "changes": []map[string]any{{"path": "/hum/a", "op": "add", "content_b64": ""}}}
	r1 := h.do("POST", "/api/v1/drafts/"+draftID+"/changes", secretAdmin, "w", body)
	r1.errObj(t, 412, apierr.RevMismatch)
	r2 := h.do("POST", "/api/v1/drafts/"+draftID+"/changes", secretAdmin, "w", body)
	if r2.status != 412 || r2.header.Get("Idempotent-Replayed") != "true" || !bytes.Equal(r1.body, r2.body) {
		t.Fatalf("4xx replay: %d %v", r2.status, r2.header)
	}
	if h.core.count("WriteChanges") != 1 {
		t.Fatal("4xx re-executed")
	}
}

// ---------- happy path: draft -> changes -> merge ----------

func TestDraftChangesMerge(t *testing.T) {
	h := newHarness(t)
	oldBlob, newBlob := hashOf(0x9f), hashOf(0xc0)
	h.core.openDraft = func(c core.Caller, req core.OpenDraftRequest) (core.OpenDraftResult, error) {
		if req.Title != "diff3: keep trailing newline" || req.Base != "main" || req.Ticket != "hum#42" || req.StackedOn != "" {
			t.Errorf("open request: %+v", req)
		}
		return core.OpenDraftResult{
			Draft: core.Draft{ID: draftID, Ref: "main", State: core.DraftOpen, Rev: 0, BaseSeq: 1234, Requested: "main",
				Paths: req.Paths, ExpiresAt: t0.Add(core.DraftTTL)},
			Active: []core.ActiveChange{{Path: "/hum/internal/merge/diff3.go", DraftID: "d_01JFQ8AAAAAAAAAAAAAAAAAAAA", Owner: "user:peer1",
				Rev: 2, State: core.DraftOpen, How: "modified", LastActiveAt: t0, ExpiresAt: t0.Add(core.ActiveHintTTL)}},
		}, nil
	}
	h.core.writeChanges = func(c core.Caller, req core.WriteChangesRequest) (core.WriteChangesResult, error) {
		if req.DraftID != draftID || req.ExpectedRev != 0 || len(req.Changes) != 3 {
			t.Errorf("write request: %+v", req)
		}
		ch := req.Changes
		if ch[0].Op != core.OpModify || *ch[0].BaseBlob != oldBlob || *ch[0].NewBlob != newBlob || ch[0].Mode != core.ModeFile ||
			ch[1].Op != core.OpAdd || string(ch[1].Content) != "package merge\n" || ch[1].BaseBlob != nil ||
			ch[2].Op != core.OpDelete || ch[2].Content != nil {
			t.Errorf("changes: %+v", ch)
		}
		return core.WriteChangesResult{DraftID: draftID, Rev: 1, State: core.DraftOpen, Changed: []core.DraftFile{
			{Path: ch[0].Path, Op: core.OpModify, BaseBlob: &oldBlob, NewBlob: &newBlob, NewMode: core.ModeFile, Rev: 1},
			{Path: ch[2].Path, Op: core.OpDelete, BaseBlob: &oldBlob, Rev: 1},
		}}, nil
	}
	h.core.merge = func(c core.Caller, req core.MergeRequest) (core.MergeResult, error) {
		if req.DraftID != draftID || req.Rev != 1 {
			t.Errorf("merge request: %+v", req)
		}
		return core.MergeResult{Ref: "main", Seq: 1237, ChangesetHash: hashOf(0xe3), Attempts: 1,
			AutoMerged: []core.AutoMergedFile{{Path: "/hum/internal/merge/diff3.go", WithSeq: 1235, WithRef: "main@1235", Strategy: core.StrategyText}}}, nil
	}

	// open
	r := h.do("POST", "/api/v1/drafts", secretAdmin, "sess-7f3a:turn-4:1", map[string]any{
		"title": "diff3: keep trailing newline", "paths": []string{"/hum/internal/merge/"}, "base": "main", "stacked_on": nil, "ticket": "hum#42"})
	if r.status != 201 {
		t.Fatalf("open: %d %s", r.status, r.body)
	}
	m := r.json(t)
	base := m["base"].(map[string]any)
	if m["draft_id"] != draftID || m["state"] != "open" || m["rev"] != float64(0) || base["seq"] != float64(1234) ||
		base["requested"] != "main" || base["stacked_on"] != nil || m["expires_at"] != "2027-01-02T10:00:00Z" ||
		m["active_changes"].([]any)[0].(map[string]any)["how"] != "modified" {
		t.Fatalf("open body: %s", r.body)
	}
	checkEncode(t, h, "OpenDraft", r)

	// changes
	r = h.do("POST", "/api/v1/drafts/"+draftID+"/changes", secretAdmin, "sess-7f3a:turn-4:2", map[string]any{
		"expected_rev": 0, "message": "keep trailing newline",
		"changes": []map[string]any{
			{"path": "/hum/internal/merge/diff3.go", "op": "modify", "base_blob": hashStr(oldBlob), "new_blob": hashStr(newBlob), "mode": "file"},
			{"path": "/hum/internal/merge/diff3_test.go", "op": "add", "content_b64": "cGFja2FnZSBtZXJnZQo=", "mode": "file"},
			{"path": "/hum/internal/merge/old.go", "op": "delete", "base_blob": hashStr(oldBlob)},
		}})
	if r.status != 200 {
		t.Fatalf("changes: %d %s", r.status, r.body)
	}
	m = r.json(t)
	changed := m["changed"].([]any)
	if m["rev"] != float64(1) || len(changed) != 2 || changed[1].(map[string]any)["new_blob"] != nil ||
		changed[0].(map[string]any)["mode"] != "file" {
		t.Fatalf("changes body: %s", r.body)
	}
	checkEncode(t, h, "WriteChanges", r)

	// merge
	r = h.do("POST", "/api/v1/drafts/"+draftID+"/merge", secretAdmin, "sess-7f3a:turn-5:1", map[string]any{"rev": 1})
	if r.status != 200 {
		t.Fatalf("merge: %d %s", r.status, r.body)
	}
	m = r.json(t)
	am := m["auto_merged"].([]any)[0].(map[string]any)
	if m["merged"] != true || m["unchanged"] != false || m["seq"] != float64(1237) || m["changeset_hash"] != hashStr(hashOf(0xe3)) ||
		am["with"] != "main@1235" || am["with_seq"] != float64(1235) || am["strategy"] != "text" ||
		len(m["dropped"].([]any)) != 0 || m["attempts"] != float64(1) {
		t.Fatalf("merge body: %s", r.body)
	}
	checkEncode(t, h, "Merge", r)
}

// checkEncode asserts core got a non-nil Idempotency whose Encode renders
// exactly the response the handler sent.
func checkEncode(t *testing.T, h *harness, call string, r resp) {
	t.Helper()
	idem := h.core.lastIdem(call)
	if idem == nil || idem.Encode == nil || idem.Key == "" || len(idem.ScopeHash) != 32 {
		t.Fatalf("%s: idempotency not passed: %+v", call, idem)
	}
	var res any
	switch call {
	case "OpenDraft":
		res, _ = h.core.openDraft(core.Caller{}, core.OpenDraftRequest{Paths: []string{"/hum/internal/merge/"}, Title: "diff3: keep trailing newline", Base: "main", Ticket: "hum#42"})
	case "WriteChanges":
		res = mustWrite(t, h)
	case "Merge":
		res, _ = h.core.merge(core.Caller{}, core.MergeRequest{DraftID: draftID, Rev: 1})
	}
	status, body, err := idem.Encode(res, nil)
	if err != nil || status != r.status || !bytes.Equal(body, r.body) {
		t.Fatalf("%s: Encode = %d %s (%v); handler sent %d %s", call, status, body, err, r.status, r.body)
	}
	// And for an error, Encode gives the error envelope with this status.
	status, body, err = idem.Encode(nil, &core.Error{Code: apierr.DraftClosed, Message: "closed", Details: &core.DraftClosedDetails{DraftID: draftID, State: core.DraftMerged, MergedSeq: 5}})
	if err != nil || status != 409 || !bytes.Contains(body, []byte(`"code":"DRAFT_CLOSED"`)) || !bytes.Contains(body, []byte(`"merged_seq":5`)) {
		t.Fatalf("%s: Encode(err) = %d %s %v", call, status, body, err)
	}
	// The stored record is the response.
	rec, ok := h.idem.Get(idem.ScopeHash)
	if !ok || rec.State != IdemDone || rec.StatusCode != r.status || !bytes.Equal(rec.Response, r.body) {
		t.Fatalf("%s: stored %+v", call, rec)
	}
}

func mustWrite(t *testing.T, h *harness) core.WriteChangesResult {
	old, nb := hashOf(0x9f), hashOf(0xc0)
	ch := []core.Change{
		{Path: "/hum/internal/merge/diff3.go", Op: core.OpModify, BaseBlob: &old, NewBlob: &nb, Mode: core.ModeFile},
		{Path: "/hum/internal/merge/diff3_test.go", Op: core.OpAdd, Content: []byte("package merge\n"), Mode: core.ModeFile},
		{Path: "/hum/internal/merge/old.go", Op: core.OpDelete, BaseBlob: &old},
	}
	res, err := h.core.writeChanges(core.Caller{}, core.WriteChangesRequest{DraftID: draftID, Changes: ch})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestMergeUnchanged(t *testing.T) {
	h := newHarness(t)
	h.core.merge = func(core.Caller, core.MergeRequest) (core.MergeResult, error) {
		return core.MergeResult{Ref: "main", Seq: 1236, Unchanged: true, Dropped: []string{"/hum/a"}, Attempts: 1}, nil
	}
	r := h.do("POST", "/api/v1/drafts/"+draftID+"/merge", secretAdmin, "u", map[string]any{"rev": 2})
	m := r.json(t)
	if r.status != 200 || m["unchanged"] != true || m["changeset_hash"] != nil || m["seq"] != float64(1236) {
		t.Fatalf("unchanged: %d %s", r.status, r.body)
	}
	if _, ok := m["changeset_hash"]; !ok {
		t.Fatal("changeset_hash must be present (null)")
	}
}

// ---------- request validation ----------

func TestWriteValidation(t *testing.T) {
	h := newHarness(t)
	url := "/api/v1/drafts/" + draftID + "/changes"
	big := strings.Repeat("A", (core.InlineContentLimit/3+2)*4)
	tests := []struct {
		name string
		body any
		code apierr.Code
	}{
		{"no body", nil, apierr.InvalidArgument},
		{"not json", "{", apierr.InvalidArgument},
		{"missing expected_rev", map[string]any{"changes": []map[string]any{{"path": "/hum/a", "op": "delete", "base_blob": hashStr(hashOf(1))}}}, apierr.InvalidArgument},
		{"wrong type", map[string]any{"expected_rev": "0"}, apierr.InvalidArgument},
		{"no changes", map[string]any{"expected_rev": 0, "changes": []any{}}, apierr.InvalidArgument},
		{"bad op", map[string]any{"expected_rev": 0, "changes": []map[string]any{{"path": "/hum/a", "op": "rename"}}}, apierr.InvalidArgument},
		{"two sources", map[string]any{"expected_rev": 0, "changes": []map[string]any{{"path": "/hum/a", "op": "add", "content_b64": "", "new_blob": hashStr(hashOf(1))}}}, apierr.InvalidArgument},
		{"delete with content", map[string]any{"expected_rev": 0, "changes": []map[string]any{{"path": "/hum/a", "op": "delete", "content_b64": ""}}}, apierr.InvalidArgument},
		{"bad hash", map[string]any{"expected_rev": 0, "changes": []map[string]any{{"path": "/hum/a", "op": "delete", "base_blob": "sha1:00"}}}, apierr.InvalidArgument},
		{"bad base64", map[string]any{"expected_rev": 0, "changes": []map[string]any{{"path": "/hum/a", "op": "add", "content_b64": "!!"}}}, apierr.InvalidArgument},
		{"inline too large", map[string]any{"expected_rev": 0, "changes": []map[string]any{{"path": "/hum/a", "op": "add", "content_b64": big}}}, apierr.TooLarge},
		{"too many changes", map[string]any{"expected_rev": 0, "changes": make([]map[string]any, 1001)}, apierr.TooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h.do("POST", url, secretAdmin, "v-"+tt.name, tt.body).errObj(t, apierr.HTTPStatus(tt.code), tt.code)
		})
	}
	if h.core.count("WriteChanges") != 0 {
		t.Fatal("core called with invalid input")
	}
	// Invalid requests consume no key: the same key works afterwards.
	h.core.writeChanges = func(core.Caller, core.WriteChangesRequest) (core.WriteChangesResult, error) {
		return core.WriteChangesResult{DraftID: draftID, Rev: 1, State: core.DraftOpen}, nil
	}
	ok := map[string]any{"expected_rev": 0, "changes": []map[string]any{{"path": "/hum/a", "op": "add", "content_b64": ""}}}
	if r := h.do("POST", url, secretAdmin, "v-no changes", ok); r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
}

func TestBodyTooLarge(t *testing.T) {
	h := newHarness(t)
	h.srv = New(Config{Core: h.core, MemoryIdem: true, Logger: quiet, MaxBodyBytes: 64})
	r := h.do("POST", "/api/v1/drafts", secretAdmin, "k", `{"title":"`+strings.Repeat("x", 100)+`","paths":["/hum/"]}`)
	r.errObj(t, 413, apierr.TooLarge)
}

// ---------- reads ----------

func TestReadFile(t *testing.T) {
	h := newHarness(t)
	blob := hashOf(0x9f)
	h.core.readFiles = func(c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		if req.Version != "main" || len(req.Files) != 1 || !req.Hints {
			t.Errorf("read request: %+v", req)
		}
		f := core.FileResult{Path: req.Files[0].Path, Exists: true, Blob: blob, Mode: core.ModeFile, Size: 6120, IsText: true, TotalLines: 212}
		if l := req.Files[0].Lines; len(l) > 0 {
			if l[0] != (core.LineRange{From: 10, To: 40}) || l[1] != (core.LineRange{From: 80, To: 0}) {
				t.Errorf("lines: %+v", l)
			}
			f.Ranges = []core.LineSlice{{From: 10, To: 40, Text: "func Merge3"}}
		} else {
			f.Content = []byte("package merge\n")
		}
		return core.ReadFilesResult{Version: core.ResolvedVersion{Kind: core.VersionRefHead, Ref: "main", Seq: 1236}, Files: []core.FileResult{f}}, nil
	}
	r := h.do("GET", "/api/v1/files?path=/hum/internal/merge/diff3.go&lines=10-40,80-", secretAdmin, "", nil)
	if r.status != 200 || r.header.Get("X-Hum-Seq") != "1236" {
		t.Fatalf("%d %v %s", r.status, r.header, r.body)
	}
	m := r.json(t)
	if m["ref"] != "main" || m["seq"] != float64(1236) || m["draft_rev"] != nil || m["blob"] != hashStr(blob) ||
		m["total_lines"] != float64(212) || m["ranges"].([]any)[0].(map[string]any)["to"] != float64(40) || m["content"] != nil {
		t.Fatalf("body: %s", r.body)
	}
	r = h.do("GET", "/api/v1/files?path=/hum/a.go", secretAdmin, "", nil)
	if m := r.json(t); m["content"] != "package merge\n" || m["ranges"] != nil {
		t.Fatalf("whole file: %s", r.body)
	}
	h.do("GET", "/api/v1/files?path=/hum/a.go&lines=0-3", secretAdmin, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/files?path=/hum/a.go&lines=5-3", secretAdmin, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/files", secretAdmin, "", nil).errObj(t, 400, apierr.InvalidArgument)
	// Op check applies to reads too.
	h.core.readFiles = nil
	nokey := callers[secretReadOnly]
	nokey.Ops = nil
	callers["hum_"+strings.Repeat("F", 42)+"A"] = nokey
	defer delete(callers, "hum_"+strings.Repeat("F", 42)+"A")
	h.do("GET", "/api/v1/files?path=/hum/docs/a.md", "hum_"+strings.Repeat("F", 42)+"A", "", nil).errObj(t, 403, apierr.OpForbidden)
}

// Text that is not valid UTF-8 (is_text only means no NUL near the start)
// must reach the reader byte for byte: a JSON string would replace its bad
// bytes, and the content would no longer match blob.
func TestReadFileNotUTF8(t *testing.T) {
	h := newHarness(t)
	raw := []byte("ok \xe8\n\xc2\x85 tail\n")
	h.core.readFiles = func(c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		res := core.ReadFilesResult{Version: core.ResolvedVersion{Kind: core.VersionRefHead, Ref: "main", Seq: 7}}
		for _, f := range req.Files {
			res.Files = append(res.Files, core.FileResult{Path: f.Path, Exists: true, Blob: hashOf(1), Mode: core.ModeFile, Size: int64(len(raw)), IsText: true, TotalLines: 2, Content: raw})
		}
		return res, nil
	}
	want := base64.StdEncoding.EncodeToString(raw)
	one := h.do("GET", "/api/v1/files?path=/hum/a.txt", secretAdmin, "", nil).json(t)
	if one["content_b64"] != want || one["content"] != nil || one["is_text"] != true {
		t.Fatalf("GET /files: %v", one)
	}
	many := h.do("POST", "/api/v1/files:batchGet", secretAdmin, "", map[string]any{"files": []map[string]any{{"path": "/hum/a.txt"}}}).json(t)
	if f := many["files"].([]any)[0].(map[string]any); f["content_b64"] != want || f["content"] != nil {
		t.Fatalf("batchGet: %v", f)
	}
}

func TestReadFilePruned(t *testing.T) {
	h := newHarness(t)
	h.core.readFiles = func(c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		return core.ReadFilesResult{Version: core.ResolvedVersion{Kind: core.VersionRefSeq, Ref: "main", Seq: 1200}, Files: []core.FileResult{{
			Path: "/kb/x.json", Exists: true, Pruned: &core.VersionPrunedDetails{Path: "/kb/x.json", Version: "main@1200",
				Pruned: core.PrunedRange{From: "main@1003", To: "main@1388", Changes: 214}, OldestKept: "main@1388"}}}}, nil
	}
	e := h.do("GET", "/api/v1/files?path=/kb/x.json&ref=main@1200", secretAdmin, "", nil).errObj(t, 410, apierr.VersionPruned)
	if d := e["details"].(map[string]any); d["oldest_kept"] != "main@1388" || d["pruned"].(map[string]any)["changes"] != float64(214) {
		t.Fatalf("details: %v", d)
	}
	if next := e["next"].([]any)[0]; next != "hum cat /kb/x.json --ref main@1388" {
		t.Fatalf("next: %v", next)
	}
}

func TestGetDraftHeader(t *testing.T) {
	h := newHarness(t)
	closed := t0
	h.core.getDraft = func(c core.Caller, id string) (core.Draft, error) {
		return core.Draft{ID: id, Ref: "main", State: core.DraftAbandoned, Rev: 3, BaseSeq: 10, Owner: "user:alice",
			By: core.Provenance{Author: "user:alice", ActorKind: core.ActorAgent, AgentSession: "s_1"}, ClosedAt: &closed,
			ExpiresAt: t0, CreatedAt: t0, UpdatedAt: t0}, nil
	}
	r := h.do("GET", "/api/v1/drafts/"+draftID, secretAdmin, "", nil)
	if r.status != 200 || r.header.Get("X-Hum-Draft-Rev") != "3" {
		t.Fatalf("%d %v", r.status, r.header)
	}
	m := r.json(t)
	if m["state"] != "abandoned" || m["restore_until"] != "2027-01-18T10:00:00Z" || m["merged_seq"] != nil ||
		m["by"].(map[string]any)["actor_kind"] != "agent" || len(m["files"].([]any)) != 0 {
		t.Fatalf("draft: %s", r.body)
	}
}

// ---------- error codes stay in sync (apierr package comment) ----------

func TestCodesInOpenAPIAndErrorsDoc(t *testing.T) {
	spec, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Skip("openapi.yaml not found:", err)
	}
	doc, err := os.ReadFile("../../docs/errors.md")
	if err != nil {
		t.Skip("errors.md not found:", err)
	}
	for code := range apierr.Specs {
		if !bytes.Contains(spec, []byte(code)) {
			t.Errorf("%s missing from api/openapi.yaml", code)
		}
		if !bytes.Contains(doc, []byte("`"+string(code)+"`")) {
			t.Errorf("%s missing from docs/errors.md", code)
		}
	}
}

func TestOtherReads(t *testing.T) {
	h := newHarness(t)
	r := h.do("GET", "/api/v1/refs", secretReadOnly, "", nil)
	if m := r.json(t); r.status != 200 || len(m["refs"].([]any)) != 2 ||
		m["refs"].([]any)[1].(map[string]any)["frozen_reason"] != "import" || m["refs"].([]any)[0].(map[string]any)["head_hash"] != hashStr(hashOf(7)) {
		t.Fatalf("refs: %d %s", r.status, r.body)
	}

	r = h.do("GET", "/api/v1/tree?ref=main@1236&path=/hum/internal/&depth=1&limit=200", secretReadOnly, "", nil)
	m := r.json(t)
	entries := m["entries"].([]any)
	dir, file := entries[0].(map[string]any), entries[1].(map[string]any)
	if r.status != 200 || r.header.Get("X-Hum-Seq") != "" || m["next_cursor"] != nil || m["seq"] != float64(1236) ||
		len(dir) != 3 || dir["level"] != float64(0) || file["level"] != float64(1) ||
		file["blob"] != hashStr(hashOf(4)) || file["size"] != float64(312) || file["mode"] != "file" {
		t.Fatalf("tree: %d %v %s", r.status, r.header, r.body)
	}
	h.do("GET", "/api/v1/tree?path=/hum/&depth=9", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/tree?path=/hum/&limit=1001", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)

	r = h.do("GET", "/api/v1/history?path=/hum/a.go", secretReadOnly, "", nil)
	m = r.json(t)
	e := m["entries"].([]any)[0].(map[string]any)
	if r.status != 200 || m["next_cursor"] != "c2" || e["kind"] != "change" || e["op"] != "modify" || e["old_blob"] != nil ||
		e["by"].(map[string]any)["ticket"] != "hum#42" {
		t.Fatalf("history: %s", r.body)
	}

	r = h.do("GET", "/api/v1/diff?from=main@1230&to=draft/d_x@r2&prefix=/hum/", secretReadOnly, "", nil)
	m = r.json(t)
	de := m["entries"].([]any)[0].(map[string]any)
	if r.status != 200 || m["from"] != "main@1230" || m["to"] != "draft/d_x@r2" || de["new_blob"] != nil || de["old_mode"] != "file" {
		t.Fatalf("diff: %s", r.body)
	}
	h.do("GET", "/api/v1/diff?from=main@1&to=main&prefix=/hum/&format=patch", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/diff?from=main@1&prefix=/hum/", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)

	r = h.do("GET", "/api/v1/active-changes?paths=/hum/a/,/hum/b.md&exclude_draft=d_me", secretReadOnly, "", nil)
	if r.status != 200 || string(r.body) != `{"items":[]}` {
		t.Fatalf("active: %d %s", r.status, r.body)
	}
}

func TestKeys(t *testing.T) {
	h := newHarness(t)
	issue := map[string]any{"kind": "session", "paths": []string{"/hum/docs/"}, "ops": []string{"read", "write"}, "expires_in": 3600, "agent_session": "s_1"}
	h.do("POST", "/api/v1/keys", secretWriter, "k", issue).errObj(t, 403, apierr.OpForbidden)
	h.do("POST", "/api/v1/keys", secretAdmin, "k", map[string]any{"kind": "robot", "paths": []string{"/"}, "ops": []string{"read"}}).errObj(t, 400, apierr.InvalidArgument)
	h.do("POST", "/api/v1/keys", secretAdmin, "k", map[string]any{"kind": "session", "paths": []string{"/"}, "ops": []string{"read"}, "expires_in": 10}).errObj(t, 400, apierr.InvalidArgument)

	r := h.do("POST", "/api/v1/keys", secretAdmin, "k", issue)
	m := r.json(t)
	key := m["key"].(map[string]any)
	if r.status != 201 || !strings.HasPrefix(m["secret"].(string), "hum_") || key["kind"] != "session" ||
		key["expires_at"] != "2026-12-19T11:00:00Z" || key["parent_key_id"] != callers[secretAdmin].KeyID || key["can_merge"] != false {
		t.Fatalf("issue: %d %s", r.status, r.body)
	}
	// The stored reply has no secret (D40); TestIssueKeyReplayNeverStoresSecret.
	if rec, ok := h.idem.Get(h.core.lastIdem("IssueKey").ScopeHash); !ok || rec.StatusCode != 201 || bytes.Contains(rec.Response, []byte(m["secret"].(string))) {
		t.Fatalf("issue stored: %+v", rec)
	}

	h.do("DELETE", "/api/v1/keys/k_01JFR3ZB8W1V2Q6X7Y8Z9A0B9Z", secretAdmin, "", nil).errObj(t, 400, apierr.IdemKeyRequired)
	r = h.do("DELETE", "/api/v1/keys/k_01JFR3ZB8W1V2Q6X7Y8Z9A0B9Z?reason=done", secretAdmin, "rv", nil)
	if m := r.json(t); r.status != 200 || m["revoked_reason"] != "done" || m["revoked_at"] != "2026-12-19T10:00:00Z" {
		t.Fatalf("revoke: %d %s", r.status, r.body)
	}
	checkStored(t, h, "RevokeKey", r)
	// Same key, other reason: a different request.
	h.do("DELETE", "/api/v1/keys/k_01JFR3ZB8W1V2Q6X7Y8Z9A0B9Z?reason=other", secretAdmin, "rv", nil).errObj(t, 422, apierr.IdemKeyReused)

	r = h.do("GET", "/api/v1/keys?include_revoked=true", secretAdmin, "", nil)
	if r.status != 200 || string(r.body) != `{"keys":[],"next_cursor":null}` {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	h.do("GET", "/api/v1/keys", secretWriter, "", nil).errObj(t, 403, apierr.OpForbidden)
	if r := h.do("GET", "/api/v1/keys/"+callers[secretWriter].KeyID, secretWriter, "", nil); r.status != 200 {
		t.Fatalf("get own key without issue: %d %s", r.status, r.body)
	}
	h.do("GET", "/api/v1/keys/k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", secretWriter, "", nil).errObj(t, 404, apierr.NotFound)
}

// checkStored asserts core got an Idempotency and the stored row equals the
// response.
func checkStored(t *testing.T, h *harness, call string, r resp) {
	t.Helper()
	idem := h.core.lastIdem(call)
	if idem == nil || idem.Encode == nil {
		t.Fatalf("%s: no idempotency", call)
	}
	rec, ok := h.idem.Get(idem.ScopeHash)
	if !ok || rec.State != IdemDone || rec.StatusCode != r.status || !bytes.Equal(rec.Response, r.body) {
		t.Fatalf("%s: stored %+v", call, rec)
	}
}
