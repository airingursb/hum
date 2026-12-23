package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Multipart upload handlers (multipart.go, D46) against the fake core.

const uploadID = "u_01JFR2K9Q8AB3CD4EF5GH6JK7M"

func (f *fakeCore) StartUpload(_ context.Context, c core.Caller, req core.StartUploadRequest) (core.UploadStatus, error) {
	f.record("StartUpload", req.Idem)
	return f.startUpload(c, req)
}

func (f *fakeCore) SignUploadParts(_ context.Context, c core.Caller, req core.SignUploadPartsRequest) ([]core.SignedPart, error) {
	f.record("SignUploadParts", nil)
	return f.signParts(c, req)
}

func (f *fakeCore) CompleteUpload(_ context.Context, c core.Caller, draft, upload string, idem *core.Idempotency) (core.UploadStatus, error) {
	f.record("CompleteUpload", idem)
	return f.completeUpload(c, draft, upload)
}

func (f *fakeCore) GetUpload(_ context.Context, c core.Caller, draft, upload string) (core.UploadStatus, error) {
	f.record("GetUpload", nil)
	return f.getUpload(c, draft, upload)
}

func (f *fakeCore) AbortUpload(_ context.Context, c core.Caller, draft, upload string, idem *core.Idempotency) error {
	f.record("AbortUpload", idem)
	return f.abortUpload(c, draft, upload)
}

// receiving is a fresh multipart upload of 200 MiB in 13 parts of 16 MiB.
func receiving(sha core.Hash) core.UploadStatus {
	return core.UploadStatus{
		UploadResult: core.UploadResult{UploadID: uploadID, SHA256: sha, Size: 200 << 20, State: core.UploadReceiving},
		PartSize:     16 << 20, PartCount: 13, ExpiresAt: t0.Add(core.MultipartUploadTTL),
	}
}

func uploadsPath(rest string) string { return "/api/v1/drafts/" + draftID + "/uploads" + rest }

func TestStartUpload(t *testing.T) {
	h := newHarness(t)
	sha := hashOf(0x5a)
	var got core.StartUploadRequest
	h.core.startUpload = func(c core.Caller, req core.StartUploadRequest) (core.UploadStatus, error) {
		got = req
		if req.DraftID != draftID {
			return core.UploadStatus{}, notFoundDraft(req.DraftID)
		}
		if strings.HasPrefix(req.Path, "/etc/") {
			return core.UploadStatus{}, &core.Error{Code: apierr.PathForbidden, Message: "no", Details: &core.PathForbiddenDetails{Path: req.Path, Need: core.OpWrite}}
		}
		if req.Path == "/hum/staged.bin" {
			u := receiving(req.SHA256)
			u.State, u.AlreadyStaged, u.IsText = core.UploadVerified, true, false
			verified := t0
			u.VerifiedAt = &verified
			return u, nil
		}
		return receiving(req.SHA256), nil
	}
	body := map[string]any{"path": "/hum/big.bin", "sha256": hashStr(sha), "size": 200 << 20}
	r := writeTwice(t, h, "StartUpload", "POST", uploadsPath(":start"), secretWriter, "k-start", body, 201)
	m := r.json(t)
	if m["upload_id"] != uploadID || m["state"] != "receiving" || m["part_size"] != float64(16<<20) || m["part_count"] != float64(13) ||
		m["expires_at"] != "2026-12-20T10:00:00Z" || m["sha256"] != hashStr(sha) || m["size"] != float64(200<<20) {
		t.Fatalf("start: %s", r.body)
	}
	for _, k := range []string{"is_text", "verified_at", "void_reason", "error"} {
		if _, ok := m[k]; ok {
			t.Fatalf("a receiving upload has no %s: %s", k, r.body)
		}
	}
	checkShape(t, loadSpec(t), specSchema(t, loadSpec(t), "Upload"), jsonOf(t, m), "Upload")
	if got.Path != "/hum/big.bin" || got.SHA256 != sha || got.Size != 200<<20 || got.Idem == nil || got.Idem.Key != "k-start" {
		t.Fatalf("core got %+v", got)
	}

	// Already verified in this draft: 200, nothing started.
	r = h.do("POST", uploadsPath(":start"), secretWriter, "k-staged", map[string]any{"path": "/hum/staged.bin", "sha256": hashStr(sha), "size": 200 << 20})
	if m := r.json(t); r.status != 200 || m["state"] != "verified" || m["is_text"] != false || m["verified_at"] != "2026-12-19T10:00:00Z" {
		t.Fatalf("staged: %d %s", r.status, r.body)
	}

	// Bad requests never reach core or take the key.
	calls := h.core.count("StartUpload")
	for _, c := range []struct {
		body  any
		field string
	}{
		{map[string]any{"sha256": hashStr(sha), "size": 200 << 20}, "path"},
		{map[string]any{"path": "/hum/a", "size": 200 << 20}, "sha256"},
		{map[string]any{"path": "/hum/a", "sha256": "abc", "size": 200 << 20}, "sha256"},
		{map[string]any{"path": "/hum/a", "sha256": hashStr(sha)}, "size"},
		{map[string]any{"path": "/hum/a", "sha256": hashStr(sha), "size": -1}, "size"},
		{"not json", ""},
	} {
		e := h.do("POST", uploadsPath(":start"), secretWriter, "k-bad", c.body).errObj(t, 400, apierr.InvalidArgument)
		if d := e["details"].(map[string]any); c.field != "" && d["field"] != c.field {
			t.Fatalf("%v: details %v", c.body, d)
		}
	}
	// 100 MB and less go by PUT; next names it.
	e := h.do("POST", uploadsPath(":start"), secretWriter, "k-small", map[string]any{"path": "/hum/a", "sha256": hashStr(sha), "size": core.MaxUploadSize}).
		errObj(t, 400, apierr.InvalidArgument)
	if next := e["next"].([]any); len(next) != 1 || next[0] != "PUT /api/v1/drafts/"+draftID+"/uploads/"+hashStr(sha) {
		t.Fatalf("next: %v", e["next"])
	}
	e = h.do("POST", uploadsPath(":start"), secretWriter, "k-huge", map[string]any{"path": "/hum/a", "sha256": hashStr(sha), "size": core.MaxMultipartSize + 1}).
		errObj(t, 413, apierr.TooLarge)
	if d := e["details"].(map[string]any); d["limit"] != float64(core.MaxMultipartSize) || d["actual"] != float64(core.MaxMultipartSize+1) {
		t.Fatalf("too large details: %v", d)
	}
	if n := h.core.count("StartUpload"); n != calls {
		t.Fatalf("bad requests reached core: %d", n-calls)
	}
	// The key was not taken by a refused request: the same key now works.
	if r := h.do("POST", uploadsPath(":start"), secretWriter, "k-bad", body); r.status != 201 {
		t.Fatalf("key after a 400: %d %s", r.status, r.body)
	}

	h.do("POST", uploadsPath(":start"), secretWriter, "", body).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("POST", uploadsPath(":start"), secretReadOnly, "k-ro", body).errObj(t, 403, apierr.OpForbidden)
	h.do("POST", uploadsPath(":start"), secretWriter, "k-etc", map[string]any{"path": "/etc/x", "sha256": hashStr(sha), "size": 200 << 20}).
		errObj(t, 403, apierr.PathForbidden)
	h.do("POST", "/api/v1/drafts/d_gone/uploads:start", secretWriter, "k-gone", body).errObj(t, 404, apierr.NotFound)
}

// The temporary draft of a POST /commit in flight refuses uploads:start
// with 423 FROZEN (D45, D46); the handler passes core's answer on.
func TestStartUploadFrozen(t *testing.T) {
	h := newHarness(t)
	h.core.startUpload = func(core.Caller, core.StartUploadRequest) (core.UploadStatus, error) {
		return core.UploadStatus{}, &core.Error{Code: apierr.Frozen, Message: "this draft belongs to a commit in flight"}
	}
	h.do("POST", uploadsPath(":start"), secretWriter, "k-frozen",
		map[string]any{"path": "/hum/a", "sha256": hashStr(hashOf(1)), "size": 200 << 20}).errObj(t, 423, apierr.Frozen)
}

func TestMultipartUnavailable(t *testing.T) {
	// Core without a MultipartStore (or pgcore before it lands) answers
	// UNAVAILABLE; the handlers pass it on with Retry-After.
	h := newHarness(t)
	off := &core.Error{Code: apierr.Unavailable, Message: "multipart uploads are not enabled on this server"}
	h.core.startUpload = func(core.Caller, core.StartUploadRequest) (core.UploadStatus, error) { return core.UploadStatus{}, off }
	h.core.signParts = func(core.Caller, core.SignUploadPartsRequest) ([]core.SignedPart, error) { return nil, off }
	h.core.getUpload = func(core.Caller, string, string) (core.UploadStatus, error) { return core.UploadStatus{}, off }
	r := h.do("POST", uploadsPath(":start"), secretWriter, "k1", map[string]any{"path": "/hum/a", "sha256": hashStr(hashOf(1)), "size": 200 << 20})
	r.errObj(t, 503, apierr.Unavailable)
	if r.header.Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
	h.do("POST", uploadsPath("/"+uploadID+"/sign"), secretWriter, "", map[string]any{"parts": []int{1}}).errObj(t, 503, apierr.Unavailable)
	h.do("GET", uploadsPath("/"+uploadID), secretWriter, "", nil).errObj(t, 503, apierr.Unavailable)
}

func TestSignUploadParts(t *testing.T) {
	h := newHarness(t)
	var got core.SignUploadPartsRequest
	h.core.signParts = func(c core.Caller, req core.SignUploadPartsRequest) ([]core.SignedPart, error) {
		got = req
		if req.UploadID != uploadID {
			return nil, &core.Error{Code: apierr.NotFound, Message: "no upload " + req.UploadID}
		}
		if req.Parts[0] == 99 {
			return nil, &core.Error{Code: apierr.InvalidArgument, Message: "upload is void",
				Details: &core.UploadStateDetails{UploadID: uploadID, State: core.UploadVoid, VoidReason: core.VoidExpired, ExpiresAt: t0}}
		}
		out := make([]core.SignedPart, 0, len(req.Parts))
		for _, n := range req.Parts {
			out = append(out, core.SignedPart{PartNumber: n, Method: http.MethodPut, URL: "https://objects.example/staging/x?partNumber=" + string(rune('0'+n)),
				Header: http.Header{"Content-Length": {"16777216"}}, Expires: t0.Add(core.UploadPartURLLifetime)})
		}
		return out, nil
	}
	target := uploadsPath("/" + uploadID + "/sign")
	// Read-only POST: no Idempotency-Key.
	r := h.do("POST", target, secretWriter, "", map[string]any{"parts": []int{3, 1}})
	m := r.json(t)
	parts, _ := m["parts"].([]any)
	if r.status != 200 || len(parts) != 2 {
		t.Fatalf("sign: %d %s", r.status, r.body)
	}
	p := parts[0].(map[string]any)
	if p["part"] != float64(3) || p["method"] != "PUT" || p["expires_at"] != "2026-12-19T10:05:00Z" ||
		!reflect.DeepEqual(p["headers"], map[string]any{"Content-Length": "16777216"}) {
		t.Fatalf("part: %v", p)
	}
	checkShape(t, loadSpec(t), specSchema(t, loadSpec(t), "UploadSignResponse"), jsonOf(t, m), "UploadSignResponse")
	if !reflect.DeepEqual(got.Parts, []int{3, 1}) || got.DraftID != draftID || got.UploadID != uploadID {
		t.Fatalf("core got %+v", got)
	}

	calls := h.core.count("SignUploadParts")
	many := make([]int, MaxSignParts+1)
	for i := range many {
		many[i] = i + 1
	}
	for _, c := range []struct {
		target string
		body   any
	}{
		{target, map[string]any{"parts": []int{}}},
		{target, map[string]any{}},
		{target, map[string]any{"parts": many}},
		{target, map[string]any{"parts": []int{0}}},
		{target, map[string]any{"parts": []int{10001}}},
		{target, map[string]any{"parts": []int{2, 2}}},
		{target, "nope"},
		{uploadsPath("/u_short/sign"), map[string]any{"parts": []int{1}}},
		{uploadsPath("/sha256:" + strings.Repeat("ab", 32) + "/sign"), map[string]any{"parts": []int{1}}},
	} {
		h.do("POST", c.target, secretWriter, "", c.body).errObj(t, 400, apierr.InvalidArgument)
	}
	if n := h.core.count("SignUploadParts"); n != calls {
		t.Fatalf("bad requests reached core: %d", n-calls)
	}
	e := h.do("POST", target, secretWriter, "", map[string]any{"parts": []int{99}}).errObj(t, 400, apierr.InvalidArgument)
	if d := e["details"].(map[string]any); !reflect.DeepEqual(d, map[string]any{"upload_id": uploadID, "state": "void",
		"void_reason": "expired", "expires_at": "2026-12-19T10:00:00Z"}) {
		t.Fatalf("state details: %v", d)
	}
	h.do("POST", uploadsPath("/u_01JFR2K9Q8AB3CD4EF5GH6JK7N/sign"), secretWriter, "", map[string]any{"parts": []int{1}}).errObj(t, 404, apierr.NotFound)
	h.do("POST", target, secretReadOnly, "", map[string]any{"parts": []int{1}}).errObj(t, 403, apierr.OpForbidden)
}

func TestCompleteUpload(t *testing.T) {
	h := newHarness(t)
	sha := hashOf(0x5b)
	missing := true
	h.core.completeUpload = func(c core.Caller, draft, id string) (core.UploadStatus, error) {
		if missing {
			return core.UploadStatus{}, &core.Error{Code: apierr.BlobMissing, Message: "parts missing",
				Details: &core.BlobMissingDetails{UploadID: id, MissingParts: []int{4, 9}}}
		}
		u := receiving(sha)
		u.State = core.UploadReceived
		return u, nil
	}
	target := uploadsPath("/" + uploadID + "/complete")
	// BLOB_MISSING is a stored result: the same key replays it.
	e := h.do("POST", target, secretWriter, "k-c1", map[string]any{}).errObj(t, 422, apierr.BlobMissing)
	d := e["details"].(map[string]any)
	if d["upload_id"] != uploadID || !reflect.DeepEqual(d["missing_parts"], []any{float64(4), float64(9)}) || len(d["missing"].([]any)) != 0 {
		t.Fatalf("missing parts: %v", d)
	}
	checkShape(t, loadSpec(t), specSchema(t, loadSpec(t), "BlobMissingDetails"), d, "BlobMissingDetails")
	missing = false
	r := h.do("POST", target, secretWriter, "k-c1", map[string]any{})
	if r.status != 422 || r.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d %s", r.status, r.body)
	}
	// A new key completes; no body at all counts as {}.
	r = writeTwice(t, h, "CompleteUpload", "POST", target, secretWriter, "k-c2", nil, 202)
	if m := r.json(t); m["state"] != "received" || m["upload_id"] != uploadID {
		t.Fatalf("complete: %s", r.body)
	}
	if h.core.lastIdem("CompleteUpload").Key != "k-c2" {
		t.Fatal("idempotency key not passed to core")
	}
	calls := h.core.count("CompleteUpload")
	for _, b := range []string{"[]", "null", "nope", "3"} {
		h.do("POST", target, secretWriter, "k-bad-"+b, b).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("POST", uploadsPath("/"+hashStr(sha)+"/complete"), secretWriter, "k-sha", map[string]any{}).errObj(t, 400, apierr.InvalidArgument)
	h.do("POST", target, secretWriter, "", map[string]any{}).errObj(t, 400, apierr.IdemKeyRequired)
	if n := h.core.count("CompleteUpload"); n != calls {
		t.Fatalf("bad requests reached core: %d", n-calls)
	}
}

func TestGetUpload(t *testing.T) {
	h := newHarness(t)
	sha := hashOf(0x5c)
	states := map[string]core.UploadStatus{}
	h.core.getUpload = func(c core.Caller, draft, id string) (core.UploadStatus, error) {
		u, ok := states[id]
		if !ok {
			return core.UploadStatus{}, &core.Error{Code: apierr.NotFound, Message: "no upload " + id}
		}
		return u, nil
	}
	verifiedAt := t0.Add(time.Minute)
	v := receiving(sha)
	v.State, v.IsText, v.VerifiedAt = core.UploadVerified, true, &verifiedAt
	states["u_01JFR2K9Q8AB3CD4EF5GH6JK01"] = v
	bad := receiving(sha)
	bad.State, bad.VoidReason = core.UploadVoid, core.VoidTooShort
	states["u_01JFR2K9Q8AB3CD4EF5GH6JK02"] = bad
	gone := receiving(sha)
	gone.State, gone.VoidReason = core.UploadVoid, core.VoidAborted
	states["u_01JFR2K9Q8AB3CD4EF5GH6JK03"] = gone
	spec := loadSpec(t)

	r := h.do("GET", uploadsPath("/u_01JFR2K9Q8AB3CD4EF5GH6JK01"), secretWriter, "", nil)
	m := r.json(t)
	if r.status != 200 || m["state"] != "verified" || m["is_text"] != true || m["verified_at"] != "2026-12-19T10:01:00Z" {
		t.Fatalf("verified: %d %s", r.status, r.body)
	}
	checkShape(t, spec, specSchema(t, spec, "Upload"), m, "Upload")

	m = h.do("GET", uploadsPath("/u_01JFR2K9Q8AB3CD4EF5GH6JK02"), secretWriter, "", nil).json(t)
	e, _ := m["error"].(map[string]any)
	if m["state"] != "void" || m["void_reason"] != "too_short" || e["code"] != "HASH_MISMATCH" ||
		e["details"].(map[string]any)["expected"] != hashStr(sha) || m["is_text"] != nil {
		t.Fatalf("void: %v", m)
	}
	checkShape(t, spec, specSchema(t, spec, "Upload"), m, "Upload")

	m = h.do("GET", uploadsPath("/u_01JFR2K9Q8AB3CD4EF5GH6JK03"), secretWriter, "", nil).json(t)
	if m["void_reason"] != "aborted" || m["error"] != nil {
		t.Fatalf("aborted: %v", m)
	}
	h.do("GET", uploadsPath("/u_01JFR2K9Q8AB3CD4EF5GH6JK04"), secretWriter, "", nil).errObj(t, 404, apierr.NotFound)
	h.do("GET", uploadsPath("/"+hashStr(sha)), secretWriter, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", uploadsPath("/u_01JFR2K9Q8AB3CD4EF5GH6JK01"), secretReadOnly, "", nil).errObj(t, 403, apierr.OpForbidden)
}

func TestAbortUpload(t *testing.T) {
	h := newHarness(t)
	h.core.abortUpload = func(c core.Caller, draft, id string) error {
		if id == "u_01JFR2K9Q8AB3CD4EF5GH6JK04" {
			return &core.Error{Code: apierr.InvalidArgument, Message: "attached",
				Details: &core.UploadStateDetails{UploadID: id, State: core.UploadAttached}}
		}
		return nil
	}
	r := writeTwice(t, h, "AbortUpload", "DELETE", uploadsPath("/"+uploadID), secretWriter, "k-a", nil, 204)
	if len(r.body) != 0 {
		t.Fatalf("204 with a body: %s", r.body)
	}
	e := h.do("DELETE", uploadsPath("/u_01JFR2K9Q8AB3CD4EF5GH6JK04"), secretWriter, "k-b", nil).errObj(t, 400, apierr.InvalidArgument)
	if d := e["details"].(map[string]any); !reflect.DeepEqual(d, map[string]any{"upload_id": "u_01JFR2K9Q8AB3CD4EF5GH6JK04", "state": "attached"}) {
		t.Fatalf("details: %v", d)
	}
	h.do("DELETE", uploadsPath("/"+uploadID), secretWriter, "", nil).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("DELETE", uploadsPath("/u_x"), secretWriter, "k-c", nil).errObj(t, 400, apierr.InvalidArgument)
}

// Rate-limit costs of the multipart routes (D46, reviews of #207): start
// charges the declared size in upload_bytes, sign and complete one write,
// GET one read_files.
func TestRateLimitMultipart(t *testing.T) {
	cfg := DefaultRateLimit()
	cfg.Session.UploadBytesPerHour = 200 << 20
	cfg.Session.WritePerMin = 2
	h := rlHarness(t, cfg)
	h.core.startUpload = func(_ core.Caller, req core.StartUploadRequest) (core.UploadStatus, error) {
		return receiving(req.SHA256), nil
	}
	h.core.signParts = func(core.Caller, core.SignUploadPartsRequest) ([]core.SignedPart, error) { return nil, nil }
	h.core.getUpload = func(core.Caller, string, string) (core.UploadStatus, error) { return receiving(hashOf(1)), nil }
	start := func(key string, size int64) resp {
		return h.do("POST", uploadsPath(":start"), secretS1, key, map[string]any{"path": "/hum/a", "sha256": hashStr(hashOf(1)), "size": size})
	}
	// 2 GiB is more than the session's 200 MB an hour: it drains a full
	// bucket rather than never fitting.
	if r := start("k1", core.MaxMultipartSize); r.status != 201 {
		t.Fatalf("start 2 GiB: %d %s", r.status, r.body)
	}
	checkLimited(t, start("k2", 101<<20), ClassUploadBytes, SubjectSession, 200<<20, time.Hour)
	// A declared size is charged even when the handler would refuse it as
	// too small for multipart (9.8: only over 2 GiB or unparsable is a write).
	checkLimited(t, start("k3", 1), ClassUploadBytes, SubjectSession, 200<<20, time.Hour)
	// No bytes to charge, or over 2 GiB: a write, and the handler answers.
	start("k4", 0).errObj(t, 400, apierr.InvalidArgument)
	// Sign costs one write: after the refused start one write is left, sign passes, then the next
	// write is limited.
	if r := h.do("POST", uploadsPath("/"+uploadID+"/sign"), secretS1, "", map[string]any{"parts": []int{1}}); r.status != 200 {
		t.Fatalf("sign: %d %s", r.status, r.body)
	}
	checkLimited(t, h.do("POST", uploadsPath("/"+uploadID+"/sign"), secretS1, "", map[string]any{"parts": []int{1}}),
		ClassWrite, SubjectSession, 2, time.Minute)
	// GET is a read.
	if r := h.do("GET", uploadsPath("/"+uploadID), secretS1, "", nil); r.status != 200 {
		t.Fatalf("get: %d %s", r.status, r.body)
	}
}

func TestMultipartRouteCosts(t *testing.T) {
	h := newHarness(t)
	want := map[string][]Class{
		"POST /drafts/{draft_id}/uploads:start":             {ClassUploadBytes},
		"POST /drafts/{draft_id}/uploads/{upload}/sign":     {ClassWrite},
		"POST /drafts/{draft_id}/uploads/{upload}/complete": {ClassWrite},
		"GET /drafts/{draft_id}/uploads/{upload}":           {ClassReadFiles},
		"DELETE /drafts/{draft_id}/uploads/{upload}":        {ClassWrite},
	}
	for _, rt := range h.srv.table() {
		w, ok := want[rt.method+" "+rt.path]
		if !ok {
			continue
		}
		delete(want, rt.method+" "+rt.path)
		rc := &reqCtx{r: httptestRequest(rt.method), body: []byte(`{"path":"/hum/a","sha256":"x","size":104857601}`)}
		var got []Class
		for _, c := range rt.costs(rc) {
			got = append(got, c.class)
		}
		if !reflect.DeepEqual(got, w) {
			t.Errorf("%s %s costs %v, want %v", rt.method, rt.path, got, w)
		}
	}
	if len(want) != 0 {
		t.Fatalf("routes not in the table: %v", want)
	}
}

func httptestRequest(method string) *http.Request { return httptest.NewRequest(method, "/", nil) }
