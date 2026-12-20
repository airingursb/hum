package pgcore

import (
	"slices"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// GET /drafts and kind (D45): without a kind, temporary drafts of POST
// /commit show only while not merged or abandoned; a kind lists only that
// kind in every state asked for. GetDraft reports the kind.
func TestListDraftsByKind(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	normal := e.open(a, "normal", "/kb/a.md").Draft.ID
	kept := e.open(a, "kept", "/kb/b.md").Draft.ID
	merged := e.open(a, "merged", "/kb/c.md").Draft.ID
	abandoned := e.open(a, "abandoned", "/kb/d.md").Draft.ID
	// Stand-ins for what POST /commit leaves behind, until it is implemented.
	_, err := e.pool.Exec(e.ctx, `UPDATE drafts SET kind = 2, state = CASE draft_id WHEN $1 THEN 4 WHEN $2 THEN 5 ELSE 6 END
	    WHERE draft_id IN ($1, $2, $3)`, kept, merged, abandoned)
	must(t, err)

	all := []core.DraftState{core.DraftOpen, core.DraftConflicted, core.DraftMerged, core.DraftAbandoned}
	ids := func(req core.ListDraftsRequest) []string {
		t.Helper()
		req.States = all
		p, err := e.svc.ListDrafts(e.ctx, a, req)
		must(t, err)
		var out []string
		for _, d := range p.Drafts {
			out = append(out, d.ID)
		}
		slices.Sort(out)
		return out
	}
	sorted := func(s ...string) []string { slices.Sort(s); return s }

	if got, want := ids(core.ListDraftsRequest{}), sorted(normal, kept); !slices.Equal(got, want) {
		t.Errorf("no kind: %v, want %v", got, want)
	}
	if got, want := ids(core.ListDraftsRequest{Kind: core.DraftCommit}), sorted(kept, merged, abandoned); !slices.Equal(got, want) {
		t.Errorf("kind commit: %v, want %v", got, want)
	}
	if got, want := ids(core.ListDraftsRequest{Kind: core.DraftNormal}), sorted(normal); !slices.Equal(got, want) {
		t.Errorf("kind draft: %v, want %v", got, want)
	}
	if _, err := e.svc.ListDrafts(e.ctx, a, core.ListDraftsRequest{Kind: 9}); err == nil {
		t.Error("unknown kind accepted")
	}
	for id, want := range map[string]core.DraftKind{normal: core.DraftNormal, kept: core.DraftCommit} {
		d, err := e.svc.GetDraft(e.ctx, a, id)
		must(t, err)
		if d.Kind != want {
			t.Errorf("GetDraft(%s).Kind = %d, want %d", id, d.Kind, want)
		}
	}
}
