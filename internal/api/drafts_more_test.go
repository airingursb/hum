package api

import (
	"reflect"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func notFoundDraft(id string) error {
	return &core.Error{Code: apierr.NotFound, Message: "no draft " + id}
}

func TestListDrafts(t *testing.T) {
	h := newHarness(t)
	var got core.ListDraftsRequest
	h.core.listDrafts = func(c core.Caller, req core.ListDraftsRequest) (core.DraftPage, error) {
		got = req
		return core.DraftPage{Drafts: []core.Draft{{ID: draftID, Ref: "main", State: core.DraftConflicted, Rev: 3, BaseSeq: 1234,
			Owner: "user:bob", Paths: []string{"/hum/docs/"}, Conflicts: 2, ExpiresAt: t0, CreatedAt: t0, UpdatedAt: t0,
			Files: []core.DraftFile{{Path: "/hum/docs/a.md"}}}}, NextCursor: "n2"}, nil
	}
	r := h.do("GET", "/api/v1/drafts?owner=user:bob&state=open,conflicted&prefix=/hum/docs/&limit=5&cursor=c1", secretReadOnly, "", nil)
	m := r.json(t)
	d := m["drafts"].([]any)[0].(map[string]any)
	if r.status != 200 || m["next_cursor"] != "n2" || d["state"] != "conflicted" || d["conflicts"] != float64(2) {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	if _, ok := d["files"]; ok {
		t.Fatalf("lists omit files: %s", r.body)
	}
	want := core.ListDraftsRequest{Owner: "user:bob", States: []core.DraftState{core.DraftOpen, core.DraftConflicted}, Prefix: "/hum/docs/", Page: core.Page{Cursor: "c1", Limit: 5}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("core got %+v, want %+v", got, want)
	}
	// Defaults: own drafts, non-terminal states (core decides), limit 100.
	h.do("GET", "/api/v1/drafts", secretReadOnly, "", nil)
	if got.Owner != "" || got.States != nil || got.Page.Limit != core.DefaultPageLimit {
		t.Fatalf("defaults: %+v", got)
	}
	calls := h.core.count("ListDrafts")
	h.do("GET", "/api/v1/drafts?state=done", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/drafts?prefix=hum/", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/drafts?limit=0", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/drafts", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
	if h.core.count("ListDrafts") != calls {
		t.Fatal("bad requests reached core")
	}
}

func TestDraftDiff(t *testing.T) {
	h := newHarness(t)
	var got core.DraftDiffRequest
	h.core.draftDiff = func(c core.Caller, req core.DraftDiffRequest) (core.DiffResult, error) {
		got = req
		if req.DraftID != draftID {
			return core.DiffResult{}, notFoundDraft(req.DraftID)
		}
		nb := hashOf(3)
		return core.DiffResult{From: core.ResolvedVersion{DraftID: draftID, DraftRev: 1}, To: core.ResolvedVersion{DraftID: draftID, DraftRev: 3},
			Entries: []core.DiffEntry{{Path: "/hum/a.go", Op: core.OpAdd, NewBlob: &nb, NewMode: core.ModeFile}}}, nil
	}
	r := h.do("GET", "/api/v1/drafts/"+draftID+"/diff?rev=3&against=r1", secretReadOnly, "", nil)
	m := r.json(t)
	e := m["entries"].([]any)[0].(map[string]any)
	if r.status != 200 || m["from"] != "draft/"+draftID+"@r1" || m["to"] != "draft/"+draftID+"@r3" || e["op"] != "add" || e["old_blob"] != nil {
		t.Fatalf("diff: %d %s", r.status, r.body)
	}
	if got != (core.DraftDiffRequest{DraftID: draftID, Rev: 3, Against: 1}) {
		t.Fatalf("core got %+v", got)
	}
	h.do("GET", "/api/v1/drafts/"+draftID+"/diff?against=base", secretReadOnly, "", nil)
	if got != (core.DraftDiffRequest{DraftID: draftID}) {
		t.Fatalf("defaults: %+v", got)
	}
	for _, q := range []string{"?rev=0", "?against=r0", "?against=x1", "?against=r01", "?rev=2&against=r2", "?format=unified", "?format=patch"} {
		h.do("GET", "/api/v1/drafts/"+draftID+"/diff"+q, secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("GET", "/api/v1/drafts/d_other/diff", secretReadOnly, "", nil).errObj(t, 404, apierr.NotFound)
	h.do("GET", "/api/v1/drafts/"+draftID+"/diff", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
}

func TestDraftConflicts(t *testing.T) {
	h := newHarness(t)
	h.core.conflicts = func(c core.Caller, id string) (*core.ConflictDetails, error) {
		switch id {
		case draftID:
			b, tg := hashOf(1), hashOf(2)
			return &core.ConflictDetails{DraftID: id, Rev: 2, BaseSeq: 1234, Against: "main@1238", Conflicts: []core.Conflict{{
				Path: "/hum/a.go", Kind: core.ConflictModifyDelete, Strategy: core.StrategyText, Base: &b, Target: &tg,
				Resolve: []core.Take{core.TakeDraft, core.TakeTarget}}}}, nil
		case "d_none":
			return nil, nil
		}
		return nil, notFoundDraft(id)
	}
	r := h.do("GET", "/api/v1/drafts/"+draftID+"/conflicts", secretReadOnly, "", nil)
	m := r.json(t)
	c := m["conflicts"].([]any)[0].(map[string]any)
	if r.status != 200 || m["against"] != "main@1238" || m["rev"] != float64(2) || c["kind"] != "modify_delete" || c["draft"] != nil ||
		len(c["resolve"].([]any)) != 2 {
		t.Fatalf("conflicts: %d %s", r.status, r.body)
	}
	r = h.do("GET", "/api/v1/drafts/d_none/conflicts", secretReadOnly, "", nil)
	if m := r.json(t); r.status != 200 || m["draft_id"] != "d_none" || len(m["conflicts"].([]any)) != 0 {
		t.Fatalf("none: %d %s", r.status, r.body)
	}
	h.do("GET", "/api/v1/drafts/d_gone/conflicts", secretReadOnly, "", nil).errObj(t, 404, apierr.NotFound)
	h.do("GET", "/api/v1/drafts/"+draftID+"/conflicts", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
}

func TestRestoreDraft(t *testing.T) {
	h := newHarness(t)
	h.core.restore = func(c core.Caller, id string) (core.Draft, error) {
		switch id {
		case draftID:
			return core.Draft{ID: id, Ref: "main", State: core.DraftOpen, Rev: 2, BaseSeq: 1234, Owner: c.Principal,
				Paths: []string{"/hum/"}, ExpiresAt: t0.Add(core.DraftTTL), CreatedAt: t0, UpdatedAt: t0}, nil
		case "d_merged":
			return core.Draft{}, &core.Error{Code: apierr.DraftClosed, Message: "merged", Details: &core.DraftClosedDetails{DraftID: id, State: core.DraftMerged, MergedSeq: 1300}}
		}
		return core.Draft{}, notFoundDraft(id)
	}
	path := "/api/v1/drafts/" + draftID + "/restore"
	h.do("POST", path, secretReadOnly, "rs1", nil).errObj(t, 403, apierr.OpForbidden)
	h.do("POST", path, secretWriter, "", nil).errObj(t, 400, apierr.IdemKeyRequired)
	noCall(t, h, "Restore")

	r := writeTwice(t, h, "Restore", "POST", path, secretWriter, "rs1", nil, 200)
	if m := r.json(t); m["state"] != "open" || m["rev"] != float64(2) || m["files"] == nil || m["restore_until"] != nil {
		t.Fatalf("restore: %s", r.body)
	}
	r = writeTwice(t, h, "Restore", "POST", "/api/v1/drafts/d_merged/restore", secretWriter, "rs2", nil, 409)
	if d := r.errObj(t, 409, apierr.DraftClosed)["details"].(map[string]any); d["state"] != "merged" || d["merged_seq"] != float64(1300) {
		t.Fatalf("closed: %s", r.body)
	}
	h.do("POST", "/api/v1/drafts/d_gone/restore", secretWriter, "rs3", nil).errObj(t, 404, apierr.NotFound)
}

func TestChangeDraftScope(t *testing.T) {
	h := newHarness(t)
	var got core.ScopeRequest
	h.core.setScope = func(c core.Caller, req core.ScopeRequest) (core.ScopeResult, error) {
		got = req
		switch {
		case req.DraftID != draftID:
			return core.ScopeResult{}, notFoundDraft(req.DraftID)
		case req.ExpectedRev != 2:
			return core.ScopeResult{}, &core.Error{Code: apierr.RevMismatch, Message: "rev", Details: &core.RevMismatchDetails{DraftID: req.DraftID, Expected: req.ExpectedRev, Current: 2}}
		case len(req.Add) > 0 && req.Add[0] == "/etc/":
			return core.ScopeResult{}, &core.Error{Code: apierr.PathForbidden, Message: "no", Details: &core.PathForbiddenDetails{Path: "/etc/", Need: core.OpWrite}}
		}
		return core.ScopeResult{DraftID: req.DraftID, Rev: 2, Paths: []string{"/hum/", "/hum/docs/"},
			Active: []core.ActiveChange{{Path: "/hum/docs/a.md", DraftID: "d_x", Owner: "user:bob", Rev: 1, How: "declared", Scope: "/hum/docs/", LastActiveAt: t0, ExpiresAt: t0}}}, nil
	}
	path := "/api/v1/drafts/" + draftID + "/scope"
	for _, b := range []any{
		map[string]any{"add": []string{"/hum/docs/"}},
		map[string]any{"expected_rev": -1, "add": []string{"/hum/docs/"}},
		map[string]any{"expected_rev": 2},
		map[string]any{"expected_rev": 2, "add": []string{}, "remove": []string{}},
		map[string]any{"expected_rev": 2, "remove": []string{"docs/"}},
		`{"expected_rev":"2","add":["/hum/"]}`,
	} {
		h.do("POST", path, secretWriter, "sc0", b).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("POST", path, secretReadOnly, "sc0", map[string]any{"expected_rev": 2, "add": []string{"/hum/docs/"}}).errObj(t, 403, apierr.OpForbidden)
	noCall(t, h, "SetScope")

	body := map[string]any{"expected_rev": 2, "add": []string{"/hum/docs/"}, "remove": []string{"/hum/old.md"}}
	r := writeTwice(t, h, "SetScope", "POST", path, secretWriter, "sc1", body, 200)
	m := r.json(t)
	if m["rev"] != float64(2) || len(m["paths"].([]any)) != 2 || m["active_changes"].([]any)[0].(map[string]any)["scope"] != "/hum/docs/" {
		t.Fatalf("scope: %s", r.body)
	}
	if !reflect.DeepEqual(got.Add, []string{"/hum/docs/"}) || !reflect.DeepEqual(got.Remove, []string{"/hum/old.md"}) || got.Idem == nil {
		t.Fatalf("core got %+v", got)
	}
	writeTwice(t, h, "SetScope", "POST", path, secretWriter, "sc2", map[string]any{"expected_rev": 1, "add": []string{"/hum/x/"}}, 412).errObj(t, 412, apierr.RevMismatch)
	h.do("POST", path, secretWriter, "sc3", map[string]any{"expected_rev": 2, "add": []string{"/etc/"}}).errObj(t, 403, apierr.PathForbidden)
	h.do("POST", "/api/v1/drafts/d_gone/scope", secretWriter, "sc4", map[string]any{"expected_rev": 2, "add": []string{"/hum/"}}).errObj(t, 404, apierr.NotFound)
}
