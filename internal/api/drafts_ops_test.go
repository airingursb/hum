package api

import (
	"reflect"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// revMismatch is core's REV_MISMATCH for draftID at current rev 3.
func revMismatch(expected int) error {
	return &core.Error{Code: apierr.RevMismatch, Message: "rev", Details: &core.RevMismatchDetails{DraftID: draftID, Expected: expected, Current: 3}}
}

func TestRebaseDraft(t *testing.T) {
	h := newHarness(t)
	var got core.RebaseRequest
	h.core.rebase = func(c core.Caller, req core.RebaseRequest) (core.WriteChangesResult, error) {
		got = req
		switch {
		case req.DraftID == "d_closed":
			return core.WriteChangesResult{}, &core.Error{Code: apierr.DraftClosed, Message: "merged",
				Details: &core.DraftClosedDetails{DraftID: req.DraftID, State: core.DraftMerged, MergedSeq: 1300}}
		case req.DraftID != draftID:
			return core.WriteChangesResult{}, notFoundDraft(req.DraftID)
		case req.ExpectedRev != 3:
			return core.WriteChangesResult{}, revMismatch(req.ExpectedRev)
		case req.To == "main@1":
			return core.WriteChangesResult{}, &core.Error{Code: apierr.MergeConflict, Message: "conflicts",
				Details: &core.ConflictDetails{DraftID: draftID, Rev: 4, BaseSeq: 1, Against: "main@1",
					Conflicts: []core.Conflict{{Path: "/hum/a.go", Kind: core.ConflictBothModified, Strategy: core.StrategyText, Resolve: []core.Take{core.TakeDraft, core.TakeTarget}}}}}
		}
		return core.WriteChangesResult{DraftID: draftID, Rev: 4, State: core.DraftOpen,
			AutoMerged: []core.AutoMergedFile{{Path: "/hum/a.go", WithSeq: 1240, WithRef: "main@1240", Strategy: core.StrategyText}}}, nil
	}
	path := "/api/v1/drafts/" + draftID + "/rebase"

	// Bad bodies never reach core.
	for _, b := range []any{
		nil, "", "{", "[]",
		map[string]any{"to": "main"},
		map[string]any{"expected_rev": -1},
		map[string]any{"expected_rev": nil},
		`{"expected_rev":"3"}`,
		`{"expected_rev":3,"to":5}`,
	} {
		h.do("POST", path, secretWriter, "rb0", b).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("POST", path, secretWriter, "", map[string]any{"expected_rev": 3}).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("POST", path, secretReadOnly, "rb0", map[string]any{"expected_rev": 3}).errObj(t, 403, apierr.OpForbidden)
	h.do("POST", path, "", "rb0", map[string]any{"expected_rev": 3}).errObj(t, 401, apierr.Unauthenticated)
	noCall(t, h, "Rebase")

	r := writeTwice(t, h, "Rebase", "POST", path, secretWriter, "rb1", map[string]any{"expected_rev": 3, "to": "main@1240"}, 200)
	m := r.json(t)
	am, _ := m["auto_merged"].([]any)
	if m["draft_id"] != draftID || m["rev"] != float64(4) || m["state"] != "open" || len(am) != 1 ||
		am[0].(map[string]any)["strategy"] != "text" || am[0].(map[string]any)["with"] != "main@1240" {
		t.Fatalf("rebase: %s", r.body)
	}
	if got.DraftID != draftID || got.ExpectedRev != 3 || got.To != "main@1240" || got.Idem == nil {
		t.Fatalf("core got %+v", got)
	}
	// "to" is optional; rev 0 is a valid expected_rev.
	writeTwice(t, h, "Rebase", "POST", path, secretWriter, "rb2", map[string]any{"expected_rev": 0}, 412).errObj(t, 412, apierr.RevMismatch)
	if got.To != "" || got.ExpectedRev != 0 {
		t.Fatalf("core got %+v", got)
	}
	r = writeTwice(t, h, "Rebase", "POST", path, secretWriter, "rb3", map[string]any{"expected_rev": 3, "to": "main@1"}, 409)
	d := r.errObj(t, 409, apierr.MergeConflict)["details"].(map[string]any)
	if c := d["conflicts"].([]any)[0].(map[string]any); c["kind"] != "both_modified" || d["against"] != "main@1" {
		t.Fatalf("conflict: %s", r.body)
	}
	h.do("POST", "/api/v1/drafts/d_gone/rebase", secretWriter, "rb4", map[string]any{"expected_rev": 3}).errObj(t, 404, apierr.NotFound)
	r = h.do("POST", "/api/v1/drafts/d_closed/rebase", secretWriter, "rb5", map[string]any{"expected_rev": 3})
	if d := r.errObj(t, 409, apierr.DraftClosed)["details"].(map[string]any); d["state"] != "merged" {
		t.Fatalf("closed: %s", r.body)
	}
	// Same key, other body.
	h.do("POST", path, secretWriter, "rb1", map[string]any{"expected_rev": 3, "to": "main"}).errObj(t, 422, apierr.IdemKeyReused)
}

func TestResolveConflicts(t *testing.T) {
	h := newHarness(t)
	var got core.ResolveRequest
	h.core.resolve = func(c core.Caller, req core.ResolveRequest) (core.WriteChangesResult, error) {
		got = req
		switch {
		case req.DraftID != draftID:
			return core.WriteChangesResult{}, notFoundDraft(req.DraftID)
		case req.ExpectedRev != 3:
			return core.WriteChangesResult{}, revMismatch(req.ExpectedRev)
		case req.Resolutions[0].Path == "/hum/clean.go":
			return core.WriteChangesResult{}, &core.Error{Code: apierr.InvalidArgument, Message: "/hum/clean.go has no conflict"}
		}
		nb := hashOf(0x11)
		return core.WriteChangesResult{DraftID: draftID, Rev: 4, State: core.DraftOpen,
			Changed: []core.DraftFile{{Path: "/hum/a.go", Op: core.OpModify, NewBlob: &nb, NewMode: core.ModeFile, Rev: 4}}}, nil
	}
	path := "/api/v1/drafts/" + draftID + "/resolve"
	blob := hashStr(hashOf(0x22))
	res := func(rs ...map[string]any) map[string]any { return map[string]any{"expected_rev": 3, "resolutions": rs} }

	for name, b := range map[string]any{
		"no body":         nil,
		"not json":        "{",
		"no expected_rev": map[string]any{"resolutions": []any{map[string]any{"path": "/hum/a.go", "take": "draft"}}},
		"negative rev":    map[string]any{"expected_rev": -1, "resolutions": []any{map[string]any{"path": "/hum/a.go", "take": "draft"}}},
		"no resolutions":  map[string]any{"expected_rev": 3},
		"empty list":      res(),
		"no path":         res(map[string]any{"take": "draft"}),
		"empty path":      res(map[string]any{"path": "", "take": "draft"}),
		"no take":         res(map[string]any{"path": "/hum/a.go"}),
		"ours":            res(map[string]any{"path": "/hum/a.go", "take": "ours"}),
		"base":            res(map[string]any{"path": "/hum/a.go", "take": "base"}),
		"content none":    res(map[string]any{"path": "/hum/a.go", "take": "content"}),
		"content two":     res(map[string]any{"path": "/hum/a.go", "take": "content", "content_b64": "eA==", "new_blob": blob}),
		"draft+content":   res(map[string]any{"path": "/hum/a.go", "take": "draft", "content_b64": "eA=="}),
		"target+blob":     res(map[string]any{"path": "/hum/a.go", "take": "target", "new_blob": blob}),
		"bad base64":      res(map[string]any{"path": "/hum/a.go", "take": "content", "content_b64": "!!"}),
		"bad blob":        res(map[string]any{"path": "/hum/a.go", "take": "content", "new_blob": "xyz"}),
		"copy no version": res(map[string]any{"path": "/hum/a.go", "take": "content", "copy_from": map[string]any{"path": "/hum/b.go"}}),
		"second bad":      res(map[string]any{"path": "/hum/a.go", "take": "draft"}, map[string]any{"path": "/hum/b.go", "take": "x"}),
		"wrong type":      `{"expected_rev":3,"resolutions":{}}`,
	} {
		r := h.do("POST", path, secretWriter, "rs0", b)
		if r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
			continue
		}
		r.errObj(t, 400, apierr.InvalidArgument)
	}
	r := h.do("POST", path, secretWriter, "rs0", res(map[string]any{"path": "/hum/a.go", "take": "draft"}, map[string]any{"path": "/hum/b.go", "take": "x"}))
	if msg := r.json(t)["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "resolutions[1].take") {
		t.Fatalf("message names the entry: %q", msg)
	}
	many := make([]map[string]any, MaxResolutions+1)
	for i := range many {
		many[i] = map[string]any{"path": "/hum/a.go", "take": "draft"}
	}
	if d := h.do("POST", path, secretWriter, "rs0", res(many...)).errObj(t, 413, apierr.TooLarge)["details"].(map[string]any); d["limit"] != float64(MaxResolutions) || d["actual"] != float64(MaxResolutions+1) {
		t.Fatalf("too large details: %v", d)
	}
	h.do("POST", path, secretWriter, "", res(map[string]any{"path": "/hum/a.go", "take": "draft"})).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("POST", path, secretReadOnly, "rs0", res(map[string]any{"path": "/hum/a.go", "take": "draft"})).errObj(t, 403, apierr.OpForbidden)
	noCall(t, h, "Resolve")

	body := res(
		map[string]any{"path": "/hum/a.go", "take": "draft"},
		map[string]any{"path": "/hum/b.go", "take": "target"},
		map[string]any{"path": "/hum/c.go", "take": "content", "content_b64": "aGk="},
		map[string]any{"path": "/hum/d.go", "take": "content", "content_b64": ""},
		map[string]any{"path": "/hum/e.go", "take": "content", "new_blob": blob},
		map[string]any{"path": "/hum/f.go", "take": "content", "copy_from": map[string]any{"path": "/hum/old/f.go", "version": "main@1200"}},
	)
	r = writeTwice(t, h, "Resolve", "POST", path, secretWriter, "rs1", body, 200)
	if m := r.json(t); m["rev"] != float64(4) || m["state"] != "open" || m["changed"].([]any)[0].(map[string]any)["path"] != "/hum/a.go" {
		t.Fatalf("resolve: %s", r.body)
	}
	nb := hashOf(0x22)
	want := []core.Resolution{
		{Path: "/hum/a.go", Take: core.TakeDraft},
		{Path: "/hum/b.go", Take: core.TakeTarget},
		{Path: "/hum/c.go", Take: core.TakeContent, Content: []byte("hi")},
		{Path: "/hum/d.go", Take: core.TakeContent, Content: []byte{}},
		{Path: "/hum/e.go", Take: core.TakeContent, NewBlob: &nb},
		{Path: "/hum/f.go", Take: core.TakeContent, CopyFrom: &core.CopySource{Path: "/hum/old/f.go", Version: "main@1200"}},
	}
	if got.DraftID != draftID || got.ExpectedRev != 3 || got.Idem == nil || !reflect.DeepEqual(got.Resolutions, want) {
		t.Fatalf("core got %+v", got)
	}
	if got.Resolutions[3].Content == nil {
		t.Fatal("empty content_b64 must be an empty file, not no content")
	}

	one := res(map[string]any{"path": "/hum/a.go", "take": "draft"})
	writeTwice(t, h, "Resolve", "POST", path, secretWriter, "rs2", map[string]any{"expected_rev": 2, "resolutions": one["resolutions"]}, 412).errObj(t, 412, apierr.RevMismatch)
	h.do("POST", path, secretWriter, "rs3", res(map[string]any{"path": "/hum/clean.go", "take": "draft"})).errObj(t, 400, apierr.InvalidArgument)
	h.do("POST", "/api/v1/drafts/d_gone/resolve", secretWriter, "rs4", one).errObj(t, 404, apierr.NotFound)
	h.do("POST", path, secretWriter, "rs1", one).errObj(t, 422, apierr.IdemKeyReused)
}

func TestAbandonDraft(t *testing.T) {
	h := newHarness(t)
	closed := t0.Add(1)
	h.core.abandon = func(c core.Caller, id string) (core.Draft, error) {
		switch id {
		case draftID:
			return core.Draft{ID: id, Ref: "main", State: core.DraftAbandoned, Rev: 3, BaseSeq: 1234, Owner: c.Principal,
				Paths: []string{"/hum/"}, ExpiresAt: t0.Add(core.DraftTTL), ClosedAt: &closed, CreatedAt: t0, UpdatedAt: t0}, nil
		case "d_merged":
			return core.Draft{}, &core.Error{Code: apierr.DraftClosed, Message: "merged", Details: &core.DraftClosedDetails{DraftID: id, State: core.DraftMerged, MergedSeq: 1300}}
		}
		return core.Draft{}, notFoundDraft(id)
	}
	path := "/api/v1/drafts/" + draftID + "/abandon"

	for _, b := range []any{"{", "[]", `{"reason":5}`, map[string]any{"reason": strings.Repeat("x", MaxReasonLen+1)}} {
		h.do("POST", path, secretWriter, "ab0", b).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("POST", path, secretWriter, "", nil).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("POST", path, secretReadOnly, "ab0", nil).errObj(t, 403, apierr.OpForbidden)
	noCall(t, h, "Abandon")

	// The body is optional.
	r := writeTwice(t, h, "Abandon", "POST", path, secretWriter, "ab1", nil, 200)
	if m := r.json(t); m["draft_id"] != draftID || m["state"] != "abandoned" || m["files"] == nil {
		t.Fatalf("abandon: %s", r.body)
	}
	writeTwice(t, h, "Abandon", "POST", path, secretWriter, "ab2", map[string]any{"reason": strings.Repeat("x", MaxReasonLen)}, 200)
	writeTwice(t, h, "Abandon", "POST", path, secretWriter, "ab3", map[string]any{}, 200)
	// Same key with a reason is another request.
	h.do("POST", path, secretWriter, "ab1", map[string]any{"reason": "superseded"}).errObj(t, 422, apierr.IdemKeyReused)

	r = writeTwice(t, h, "Abandon", "POST", "/api/v1/drafts/d_merged/abandon", secretWriter, "ab4", nil, 409)
	if d := r.errObj(t, 409, apierr.DraftClosed)["details"].(map[string]any); d["state"] != "merged" || d["merged_seq"] != float64(1300) {
		t.Fatalf("closed: %s", r.body)
	}
	h.do("POST", "/api/v1/drafts/d_gone/abandon", secretWriter, "ab5", nil).errObj(t, 404, apierr.NotFound)
}
