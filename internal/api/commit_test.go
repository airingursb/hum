package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// ConflictDetails.draft_state is set only by POST /commit (D45); every other
// conflict leaves it out.
func TestConflictDetailsDraftState(t *testing.T) {
	plain, _ := json.Marshal(toConflictDetails(core.ConflictDetails{DraftID: "d_1"}))
	if strings.Contains(string(plain), "draft_state") {
		t.Fatalf("draft_state on a plain conflict: %s", plain)
	}
	kept, _ := json.Marshal(toConflictDetails(core.ConflictDetails{DraftID: "d_1", DraftState: core.DraftAbandoned}))
	if !strings.Contains(string(kept), `"draft_state":"abandoned"`) {
		t.Fatalf("draft_state missing: %s", kept)
	}
}

func commitBody(extra map[string]any) map[string]any {
	b := map[string]any{"message": "kb: register", "changes": []map[string]any{{"path": "/hum/a.md", "op": "add", "content_b64": "YQo="}}}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func TestCommitHandler(t *testing.T) {
	h := newHarness(t)
	var got core.CommitRequest
	h.core.commit = func(_ core.Caller, req core.CommitRequest) (core.CommitResult, error) {
		got = req
		return core.CommitResult{MergeResult: core.MergeResult{Ref: "main", Seq: 1237, ChangesetHash: hashOf(9), Attempts: 1}, DraftID: draftID}, nil
	}
	body := commitBody(map[string]any{"base": "main@1236", "on_conflict": "abandon", "ticket": "HUM-12"})
	r := h.do("POST", "/api/v1/commit", secretAdmin, "c1", body)
	m := r.json(t)
	if r.status != 200 || m["draft_id"] != draftID || m["merged"] != true || m["seq"].(float64) != 1237 || m["ref"] != "main" {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if got.Message != "kb: register" || got.Base != "main@1236" || got.OnConflict != core.CommitAbandon || got.Ticket != "HUM-12" ||
		len(got.Changes) != 1 || string(got.Changes[0].Content) != "a\n" || got.Idem == nil {
		t.Fatalf("core got %+v", got)
	}
	// a retry replays the stored reply without calling core again
	if r2 := h.do("POST", "/api/v1/commit", secretAdmin, "c1", body); r2.status != 200 || string(r2.body) != string(r.body) {
		t.Fatalf("replay %d %s", r2.status, r2.body)
	}
	if n := h.core.count("Commit"); n != 1 {
		t.Fatalf("core called %d times", n)
	}
}

func TestCommitHandlerRefusals(t *testing.T) {
	h := newHarness(t)
	h.core.commit = func(core.Caller, core.CommitRequest) (core.CommitResult, error) {
		t.Fatal("core called")
		return core.CommitResult{}, nil
	}
	cases := []struct {
		name   string
		secret string
		body   any
		status int
		code   apierr.Code
	}{
		{"on_behalf_of", secretAdmin, commitBody(map[string]any{"on_behalf_of": "user:bob"}), 400, apierr.InvalidArgument},
		{"no message", secretAdmin, map[string]any{"changes": commitBody(nil)["changes"]}, 400, apierr.InvalidArgument},
		{"empty message", secretAdmin, commitBody(map[string]any{"message": ""}), 400, apierr.InvalidArgument},
		{"bad on_conflict", secretAdmin, commitBody(map[string]any{"on_conflict": "merge"}), 400, apierr.InvalidArgument},
		{"other ref", secretAdmin, commitBody(map[string]any{"ref": "dev"}), 400, apierr.InvalidArgument},
		{"no changes", secretAdmin, commitBody(map[string]any{"changes": []any{}}), 400, apierr.InvalidArgument},
		{"long ticket", secretAdmin, commitBody(map[string]any{"ticket": strings.Repeat("t", 201)}), 400, apierr.InvalidArgument},
		{"trailing data", secretAdmin, `{"message":"m","changes":[{"path":"/hum/a.md","op":"add","content_b64":"YQo="}]} {}`, 400, apierr.InvalidArgument},
		{"no merge op", secretWriter, commitBody(nil), 403, apierr.MergeNotAllowed},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := h.do("POST", "/api/v1/commit", tc.secret, "r"+strings.Repeat("x", i), tc.body)
			r.errObj(t, tc.status, tc.code)
		})
	}
}

func TestCommitHandlerConflict(t *testing.T) {
	h := newHarness(t)
	h.core.commit = func(core.Caller, core.CommitRequest) (core.CommitResult, error) {
		return core.CommitResult{}, &core.Error{Code: apierr.MergeConflict, Message: "1 file(s) conflict with main@1238",
			Details: &core.ConflictDetails{DraftID: draftID, Rev: 1, BaseSeq: 1236, Against: "main@1238", DraftState: core.DraftConflicted,
				Conflicts: []core.Conflict{{Path: "/hum/a.md", Kind: core.ConflictBothModified, Strategy: core.StrategyText}}}}
	}
	r := h.do("POST", "/api/v1/commit", secretAdmin, "c1", commitBody(nil))
	d := r.errObj(t, 409, apierr.MergeConflict)["details"].(map[string]any)
	if d["draft_state"] != "conflicted" || d["draft_id"] != draftID {
		t.Fatalf("details %v", d)
	}
}
