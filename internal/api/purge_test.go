package api

import (
	"context"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// fakePurgeCore is fakeCore plus core.Purger.
type fakePurgeCore struct {
	*fakeCore
	preview func(core.Caller, core.PurgeTarget) (core.PurgePlan, error)
	purge   func(core.Caller, core.PurgeRequest) (core.PurgeResult, error)
}

var _ core.Purger = (*fakePurgeCore)(nil)

func (f *fakePurgeCore) PreviewPurge(_ context.Context, c core.Caller, t core.PurgeTarget) (core.PurgePlan, error) {
	f.record("PreviewPurge", nil)
	return f.preview(c, t)
}

func (f *fakePurgeCore) Purge(_ context.Context, c core.Caller, req core.PurgeRequest) (core.PurgeResult, error) {
	f.record("Purge", req.Idem)
	return f.purge(c, req)
}

func newPurgeHarness(t *testing.T) (*harness, *fakePurgeCore) {
	h := newHarness(t)
	pc := &fakePurgeCore{fakeCore: h.core}
	h.srv = New(Config{Core: pc, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: quiet})
	return h, pc
}

var purgeHash = core.Hash{0xab, 0xcd}

func testPurgeRecord() core.PurgeRecord {
	return core.PurgeRecord{ID: 42, Blob: purgeHash, Size: 41, PurgedAt: t0, Principal: "user:alice", KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C",
		Reason: "leaked a token", Done: true, DoneAt: &t0}
}

func TestPurgeRoutes(t *testing.T) {
	h, pc := newPurgeHarness(t)
	blob := hashStr(purgeHash)
	pc.preview = func(_ core.Caller, tg core.PurgeTarget) (core.PurgePlan, error) {
		if tg.Path != "/hum/conf.txt" || tg.Version != "main@3" {
			t.Errorf("target %+v", tg)
		}
		return core.PurgePlan{Blob: purgeHash, Size: 41, Levels: []core.Level{1},
			Versions: []core.PurgeVersion{{Ref: "main", Path: "/hum/conf.txt", FromSeq: 3, ToSeq: 4}},
			Drafts:   []core.PurgeDraftRef{{DraftID: "d_01JFR2K9Q8AB3CD4EF5GH6JK7M", State: core.DraftOpen, Path: "/hum/x", Rev: 2, Where: "current"}}}, nil
	}
	r := h.do("POST", "/api/v1/admin/purge:preview", secretAdmin, "", map[string]any{"path": "/hum/conf.txt", "ref": "main@3"})
	m := r.json(t)
	if r.status != 200 || m["blob"] != blob || len(m["versions"].([]any)) != 1 || m["purged"] != nil || len(m["blocked"].([]any)) != 0 {
		t.Fatalf("preview %d %s", r.status, r.body)
	}
	if v := m["versions"].([]any)[0].(map[string]any); v["to_seq"] != float64(4) {
		t.Fatalf("version %v", v)
	}
	// Shape errors are the HTTP layer's: both or neither target, no reason.
	if r := h.do("POST", "/api/v1/admin/purge:preview", secretAdmin, "", map[string]any{"path": "/hum/a", "blob": blob}); r.status != 400 {
		t.Fatalf("both: %d %s", r.status, r.body)
	}
	if r := h.do("POST", "/api/v1/admin/purge", secretAdmin, "p-1", map[string]any{"blob": blob}); r.status != 400 {
		t.Fatalf("no reason: %d %s", r.status, r.body)
	}
	if r := h.do("POST", "/api/v1/admin/purge", secretAdmin, "", map[string]any{"blob": blob, "reason": "x"}); r.status != 400 {
		t.Fatalf("no idempotency key: %d %s", r.status, r.body)
	}
	// Not admin: 403 before core is called.
	if r := h.do("POST", "/api/v1/admin/purge", secretWriter, "p-2", map[string]any{"blob": blob, "reason": "x"}); r.status != 403 {
		t.Fatalf("writer: %d %s", r.status, r.body)
	}

	pc.purge = func(_ core.Caller, req core.PurgeRequest) (core.PurgeResult, error) {
		if req.Target.Blob == nil || *req.Target.Blob != purgeHash || req.Reason != "leaked a token" || req.Idem == nil {
			t.Errorf("request %+v", req)
		}
		return core.PurgeResult{Record: testPurgeRecord(), Plan: core.PurgePlan{Blob: purgeHash},
			Deleted: core.PurgeDeleted{Objects: 3, Bundles: []string{"backup/bundles/l1/hum/2026-12-19.bundle"}}}, nil
	}
	r = h.do("POST", "/api/v1/admin/purge", secretAdmin, "p-3", map[string]any{"blob": blob, "reason": "leaked a token"})
	m = r.json(t)
	if r.status != 200 || m["record"] != float64(42) || m["done"] != true || m["already"] != false || m["reason"] != "leaked a token" ||
		m["deleted"].(map[string]any)["objects"] != float64(3) {
		t.Fatalf("purge %d %s", r.status, r.body)
	}

	pc.purge = func(core.Caller, core.PurgeRequest) (core.PurgeResult, error) {
		return core.PurgeResult{}, &core.Error{Code: apierr.ContentInUse, Message: "in use",
			Details: &core.ContentInUseDetails{Blob: purgeHash, Paths: []string{"/hum/conf.txt"}}}
	}
	r = h.do("POST", "/api/v1/admin/purge", secretAdmin, "p-4", map[string]any{"blob": blob, "reason": "x"})
	m = r.json(t)
	e := m["error"].(map[string]any)
	if r.status != 409 || e["code"] != "CONTENT_IN_USE" || len(e["details"].(map[string]any)["paths"].([]any)) != 1 {
		t.Fatalf("in use %d %s", r.status, r.body)
	}
	if next := e["next"].([]any); len(next) == 0 || next[0] != "hum rm /hum/conf.txt  # or hum write /hum/conf.txt with new content, then purge again" {
		t.Fatalf("next %v", next)
	}
}

func TestPurgeOffWithoutPurger(t *testing.T) {
	h := newHarness(t)
	if r := h.do("POST", "/api/v1/admin/purge:preview", secretAdmin, "", map[string]any{"blob": hashStr(purgeHash)}); r.status != 503 {
		t.Fatalf("%d %s", r.status, r.body)
	}
}

func TestReadPurged(t *testing.T) {
	h := newHarness(t)
	det := &core.PurgedDetails{Path: "/hum/docs/a.md", Version: "main@3", Blob: purgeHash, PurgedAt: t0, Record: 42}
	h.core.readFiles = func(_ core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		res := core.ReadFilesResult{Version: core.ResolvedVersion{Kind: core.VersionRefSeq, Ref: "main", Seq: 3}}
		for _, f := range req.Files {
			if f.Path == "/hum/docs/a.md" {
				res.Files = append(res.Files, core.FileResult{Path: f.Path, Exists: true, Level: 1, Purged: det})
			} else {
				res.Files = append(res.Files, core.FileResult{Path: f.Path, Exists: true, Content: []byte("b\n"), IsText: true, Level: 1})
			}
		}
		return res, nil
	}
	r := h.do("GET", "/api/v1/files?path=/hum/docs/a.md&ref=main@3", secretAdmin, "", nil)
	m := r.json(t)
	e := m["error"].(map[string]any)
	d := e["details"].(map[string]any)
	if r.status != 410 || e["code"] != "PURGED" || d["record"] != float64(42) || d["path"] != "/hum/docs/a.md" || d["blob"] != hashStr(purgeHash) {
		t.Fatalf("get %d %s", r.status, r.body)
	}
	if next := e["next"].([]any); next[0] != "hum log /hum/docs/a.md" {
		t.Fatalf("next %v", next)
	}
	r = h.do("POST", "/api/v1/files:batchGet", secretAdmin, "", map[string]any{"ref": "main@3", "files": []map[string]any{{"path": "/hum/docs/a.md"}, {"path": "/hum/docs/b.md"}}})
	m = r.json(t)
	files := m["files"].([]any)
	f0, f1 := files[0].(map[string]any), files[1].(map[string]any)
	if r.status != 200 || f0["error"] != "PURGED" || f0["content"] != nil || f0["purged"].(map[string]any)["record"] != float64(42) || f1["content"] != "b\n" {
		t.Fatalf("batch %d %s", r.status, r.body)
	}
}
