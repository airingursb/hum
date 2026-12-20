package pgcore

import (
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Someone changed the file after base on other lines: the commit merges
// automatically and reports the file in auto_merged.
func TestCommitAutoMerge(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	svc, other := e.agent("/kb/"), e.agent("/kb/")
	e.commit(other, put("/kb/log.md", "a\n"))
	e.commit(other, modify("/kb/log.md", h("a\n"), "a\nb\n"))
	r := e.directCommit(svc, core.CommitRequest{Base: "main@1", Message: "append", Changes: []core.Change{modify("/kb/log.md", h("a\n"), "a\nc\n")}})
	if r.Seq != 3 || len(r.AutoMerged) != 1 || r.AutoMerged[0].Path != "/kb/log.md" || r.AutoMerged[0].WithSeq != 2 {
		t.Fatalf("auto merge %+v", r)
	}
	if got := e.read(svc, "main", "/kb/log.md"); string(got.Content) != "a\nb\nc\n" {
		t.Fatalf("merged content %q", got.Content)
	}
}

// The same line changed after base: 409 MERGE_CONFLICT with the draft id and
// state. keep_draft (the default) leaves the temporary draft conflicted, to
// be resolved and submitted like any draft; abandon closes it. Only
// draft.conflict is sent, the conflict is the stored reply, one audit row.
func TestCommitConflict(t *testing.T) {
	for _, tc := range []struct {
		on    core.OnConflict
		state core.DraftState
	}{{"", core.DraftConflicted}, {core.OnConflictKeepDraft, core.DraftConflicted}, {core.OnConflictAbandon, core.DraftAbandoned}} {
		t.Run("on_conflict="+string(tc.on), func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			svc, other := e.agent("/kb/"), e.agent("/kb/")
			e.commit(other, put("/kb/state.md", "a\n"))
			e.commit(other, modify("/kb/state.md", h("a\n"), "b\n"))
			idem := e.commitIdem(svc, "conflict")
			_, err := e.svc.Commit(e.ctx, svc, core.CommitRequest{Base: "main@1", Message: "same line", OnConflict: tc.on, Idem: idem,
				Changes: []core.Change{modify("/kb/state.md", h("a\n"), "c\n")}})
			ce := wantCode(t, err, apierr.MergeConflict)
			det := ce.Details.(*core.ConflictDetails)
			if det.DraftID == "" || det.DraftState != tc.state || len(det.Conflicts) != 1 || det.Conflicts[0].Path != "/kb/state.md" || det.Against != "main@2" {
				t.Fatalf("details %+v", det)
			}
			d, err := e.svc.GetDraft(e.ctx, svc, det.DraftID)
			must(t, err)
			if d.Kind != core.DraftCommit || d.State != tc.state {
				t.Fatalf("draft %+v", d)
			}
			if got := e.eventTypes(det.DraftID); !slices.Equal(got, []string{string(core.EventDraftConflict)}) {
				t.Fatalf("events %v", got)
			}
			if st, status, body := e.idemRow(idem); st != 2 || status != 409 || !strings.Contains(body, "MERGE_CONFLICT") {
				t.Fatalf("idem row %d %d %s", st, status, body)
			}
			if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'commit' AND target = $1 AND error_code = 'MERGE_CONFLICT'`, "draft/"+det.DraftID); n != 1 {
				t.Fatalf("%d audit rows", n)
			}
			if e.head() != 2 {
				t.Fatalf("head moved: %d", e.head())
			}
			if tc.state == core.DraftAbandoned {
				// S4: the conflicts are kept, so a restore shows them
				if d.ClosedAt == nil || d.Conflicts != 1 {
					t.Fatalf("abandoned draft %+v", d)
				}
				rd, err := e.svc.Restore(e.ctx, svc, d.ID, nil)
				must(t, err)
				if rd.State != core.DraftOpen || rd.Conflicts != 1 {
					t.Fatalf("restored %+v", rd)
				}
				cd, err := e.svc.Conflicts(e.ctx, svc, d.ID)
				must(t, err)
				if len(cd.Conflicts) != 1 || cd.Conflicts[0].Path != "/kb/state.md" || cd.Against != "main@2" {
					t.Fatalf("conflicts after restore %+v", cd)
				}
				_, err = e.svc.Merge(e.ctx, svc, core.MergeRequest{DraftID: d.ID, Rev: rd.Rev})
				wantCode(t, err, apierr.ConflictUnresolved)
				return
			}
			// the kept draft goes on like any other: resolve, then submit
			if d.Conflicts != 1 {
				t.Fatalf("kept draft conflicts %d", d.Conflicts)
			}
			res, err := e.svc.Resolve(e.ctx, svc, core.ResolveRequest{DraftID: d.ID, ExpectedRev: d.Rev,
				Resolutions: []core.Resolution{{Path: "/kb/state.md", Take: core.TakeContent, Content: []byte("b\nc\n")}}})
			must(t, err)
			m, err := e.svc.Merge(e.ctx, svc, core.MergeRequest{DraftID: d.ID, Rev: res.Rev})
			must(t, err)
			if m.Seq != 3 {
				t.Fatalf("submit after resolve %+v", m)
			}
			cs, err := e.svc.Changeset(e.ctx, svc, "main", 3)
			must(t, err)
			if cs.Message != "same line" {
				t.Fatalf("message %q", cs.Message)
			}
		})
	}
}

// Content equal to main (7.14, D29): 200 unchanged, seq = head, no
// changeset, only draft.state_changed.
func TestCommitUnchanged(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	svc := e.agent("/kb/")
	e.commit(svc, put("/kb/a.md", "a\n"))
	idem := e.commitIdem(svc, "same")
	r := e.directCommit(svc, core.CommitRequest{Message: "again", Idem: idem, Changes: []core.Change{modify("/kb/a.md", h("a\n"), "a\n")}})
	if !r.Unchanged || r.Seq != 1 || r.ChangesetHash != (core.Hash{}) || !slices.Equal(r.Dropped, []string{"/kb/a.md"}) {
		t.Fatalf("result %+v", r)
	}
	if e.head() != 1 || e.count(`SELECT count(*) FROM changesets`) != 1 {
		t.Fatalf("head %d", e.head())
	}
	if got := e.eventTypes(r.DraftID); !slices.Equal(got, []string{string(core.EventDraftStateChanged)}) {
		t.Fatalf("events %v", got)
	}
	if st, status, body := e.idemRow(idem); st != 2 || status != 200 || !strings.Contains(body, `"unchanged":true`) {
		t.Fatalf("idem row %d %d %s", st, status, body)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'commit' AND result = $1`, int(core.AuditUnchanged)); n != 1 {
		t.Fatalf("%d unchanged audit rows", n)
	}
}

// Keys: write and merge are both needed; without merge (or without write
// on a path) nothing is created. Denials are audited as "commit".
func TestCommitPermissions(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	writer, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite}})
	merger, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpMerge}})
	narrow := e.agent("/kb/docs/")
	req := core.CommitRequest{Message: "x", Changes: []core.Change{put("/kb/a.md", "a\n")}}
	_, err := e.svc.Commit(e.ctx, writer, req)
	wantCode(t, err, apierr.MergeNotAllowed)
	_, err = e.svc.Commit(e.ctx, merger, req)
	wantCode(t, err, apierr.OpForbidden)
	_, err = e.svc.Commit(e.ctx, narrow, req)
	ce := wantCode(t, err, apierr.PathForbidden)
	if ce.Details.(*core.PathForbiddenDetails).Path != "/kb/a.md" {
		t.Fatalf("details %+v", ce.Details)
	}
	if n := e.count(`SELECT count(*) FROM drafts`); n != 0 {
		t.Fatalf("%d drafts created by denied commits", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'commit' AND result = $1`, int(core.AuditDenied)); n != 3 {
		t.Fatalf("%d denied audit rows", n)
	}
	if e.head() != 0 {
		t.Fatalf("head %d", e.head())
	}
}

// Changing the retention: section of .hum/merge.yaml needs admin (D30), as
// for a merge; the reply is final, so the temporary draft is abandoned.
func TestCommitRetentionNeedsAdmin(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	svc := e.agent("/kb/")
	cfg := "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 3\n"
	req := core.CommitRequest{Message: "cfg", Changes: []core.Change{put("/kb/.hum/merge.yaml", cfg)}}
	_, err := e.svc.Commit(e.ctx, svc, req)
	ce := wantCode(t, err, apierr.OpForbidden)
	if ce.Details.(*core.PathForbiddenDetails).Need != core.OpAdmin {
		t.Fatalf("details %+v", ce.Details)
	}
	if n := e.count(`SELECT count(*) FROM drafts WHERE kind = 2 AND state = 6`); n != 1 {
		t.Fatalf("%d abandoned temporary drafts", n)
	}
	if n := e.count(`SELECT count(*) FROM drafts WHERE state IN (1, 4)`); n != 0 {
		t.Fatalf("%d drafts left open", n)
	}
	if e.head() != 0 {
		t.Fatalf("head %d", e.head())
	}
	adm, _ := e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin}})
	if r := e.directCommit(adm, req); r.Seq != 1 {
		t.Fatalf("admin commit %+v", r)
	}
}

// Request checks: new_blob (400 with a message pointing at the three
// steps), resolve, ref, on_conflict, message, empty changes, a base that is
// not a version of main. None leaves an open draft.
func TestCommitRejects(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	svc := e.agent("/kb/")
	blob := h("big")
	for name, req := range map[string]core.CommitRequest{
		"new_blob":    {Message: "x", Changes: []core.Change{{Path: "/kb/big.bin", Op: core.OpAdd, NewBlob: &blob}}},
		"resolve":     {Message: "x", Changes: []core.Change{{Path: "/kb/a.md", Op: core.OpAdd, Content: []byte("a"), Resolve: true}}},
		"ref":         {Ref: "legacy/kb", Message: "x", Changes: []core.Change{put("/kb/a.md", "a")}},
		"on_conflict": {OnConflict: "merge_anyway", Message: "x", Changes: []core.Change{put("/kb/a.md", "a")}},
		"message":     {Message: "  ", Changes: []core.Change{put("/kb/a.md", "a")}},
		"no changes":  {Message: "x"},
		"base":        {Base: "main@9", Message: "x", Changes: []core.Change{put("/kb/a.md", "a")}},
	} {
		_, err := e.svc.Commit(e.ctx, svc, req)
		var ce *core.Error
		if !asCoreError(err, &ce) || ce.Code != apierr.InvalidArgument {
			t.Errorf("%s: %v; want INVALID_ARGUMENT", name, err)
			continue
		}
		if name == "new_blob" && (!strings.Contains(ce.Message, "content_b64") || !strings.Contains(ce.Message, "upload")) {
			t.Errorf("new_blob message %q", ce.Message)
		}
	}
	if n := e.count(`SELECT count(*) FROM drafts`); n != 0 {
		t.Fatalf("%d drafts after rejected commits", n)
	}
}

// A change that does not apply to base (BASE_MISMATCH) is final: the
// temporary draft is abandoned, main does not move.
func TestCommitBaseMismatch(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	svc := e.agent("/kb/")
	e.commit(svc, put("/kb/a.md", "a\n"))
	_, err := e.svc.Commit(e.ctx, svc, core.CommitRequest{Message: "x", Changes: []core.Change{modify("/kb/a.md", h("not a\n"), "b\n")}})
	wantCode(t, err, apierr.BaseMismatch)
	if n := e.count(`SELECT count(*) FROM drafts WHERE kind = 2 AND state = 6`); n != 1 {
		t.Fatalf("%d abandoned temporary drafts", n)
	}
	if e.head() != 1 {
		t.Fatalf("head %d", e.head())
	}
}

// copy_from is the other accepted content source.
func TestCommitCopyFrom(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	svc := e.agent("/kb/")
	e.commit(svc, put("/kb/a.md", "a\n"))
	r := e.directCommit(svc, core.CommitRequest{Message: "copy", Changes: []core.Change{
		{Path: "/kb/b.md", Op: core.OpAdd, CopyFrom: &core.CopySource{Path: "/kb/a.md", Version: "main@1"}}}})
	if r.Seq != 2 {
		t.Fatalf("result %+v", r)
	}
	if got := e.read(svc, "main", "/kb/b.md"); string(got.Content) != "a\n" {
		t.Fatalf("copied %q", got.Content)
	}
}

// GET /drafts (#84): temporary drafts that merged stay out of lists by
// state unless kind is asked for; a kept conflicted one is listed like any
// draft.
func TestCommitDraftsInLists(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	svc, other := e.agent("/kb/"), e.agent("/kb/")
	e.commit(svc, put("/kb/n.md", "n\n"))
	merged := e.directCommit(svc, core.CommitRequest{Message: "merged", Changes: []core.Change{put("/kb/m.md", "m\n")}})
	e.commit(other, modify("/kb/n.md", h("n\n"), "o\n"))
	_, err := e.svc.Commit(e.ctx, svc, core.CommitRequest{Base: "main@2", Message: "kept", Changes: []core.Change{modify("/kb/n.md", h("n\n"), "p\n")}})
	kept := wantCode(t, err, apierr.MergeConflict).Details.(*core.ConflictDetails).DraftID

	ids := func(req core.ListDraftsRequest) []string {
		t.Helper()
		p, err := e.svc.ListDrafts(e.ctx, svc, req)
		must(t, err)
		var out []string
		for _, d := range p.Drafts {
			out = append(out, d.ID)
		}
		return out
	}
	if got := ids(core.ListDraftsRequest{}); !slices.Equal(got, []string{kept}) {
		t.Fatalf("default list %v, want only the kept draft %s", got, kept)
	}
	byState := ids(core.ListDraftsRequest{States: []core.DraftState{core.DraftMerged}})
	if len(byState) != 2 || slices.Contains(byState, merged.DraftID) { // keys from e.agent share one principal
		t.Fatalf("merged drafts %v must hold the two normal drafts only, not %s", byState, merged.DraftID)
	}
	if got := ids(core.ListDraftsRequest{States: []core.DraftState{core.DraftMerged}, Kinds: []core.DraftKind{core.DraftCommit}}); !slices.Equal(got, []string{merged.DraftID}) {
		t.Fatalf("merged commit drafts %v", got)
	}
	if got := ids(core.ListDraftsRequest{States: []core.DraftState{core.DraftMerged}, Kinds: []core.DraftKind{core.DraftNormal, core.DraftCommit}}); len(got) != 3 {
		t.Fatalf("all merged drafts %v", got)
	}
	if got := ids(core.ListDraftsRequest{Prefix: "/kb/", Kinds: []core.DraftKind{core.DraftCommit}}); !slices.Equal(got, []string{kept}) {
		t.Fatalf("prefix and kind %v", got)
	}
}

func asCoreError(err error, out **core.Error) bool {
	ce, ok := err.(*core.Error)
	*out = ce
	return ok
}
