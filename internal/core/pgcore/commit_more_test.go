package pgcore

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// More POST /commit tests, ported from #210 (sosonawang) and adapted to
// D45 (new_blob is BLOB_MISSING, an abandoned conflict announces only its
// state, denials before the draft is opened are audited on "draft/-").

// One commit of two files: main moves by one, the changeset carries the
// message and the draft id, the temporary draft is kind commit with the
// ticket, only changeset.merged (with the draft id) is sent, one "commit"
// audit row on main@1 with the key, and the write left one revision with
// the key.
func TestCommitMergesOnce(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	idem := commitIdem(e, "wq-1")
	r, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "kb: register design doc", Ticket: "HUM-12", Idem: idem,
		Changes: []core.Change{put("/kb/topics/foo/owners.json", "{}\n"), put("/kb/topics/foo/index.md", "# foo\n")}})
	must(t, err)
	if r.Seq != 1 || r.Unchanged || r.Ref != "main" || r.DraftID == "" || r.ChangesetHash == (core.Hash{}) || r.Attempts != 1 {
		t.Fatalf("result %+v", r)
	}
	cs, err := e.svc.Changeset(e.ctx, a, "main", 1)
	must(t, err)
	if cs.Message != "kb: register design doc" || cs.DraftID != r.DraftID || cs.FileCount != 2 {
		t.Fatalf("changeset %+v", cs)
	}
	d, err := e.svc.GetDraft(e.ctx, a, r.DraftID)
	must(t, err)
	if d.Kind != core.DraftCommit || d.State != core.DraftMerged || d.Ticket != "HUM-12" ||
		!slices.Equal(d.Paths, []string{"/kb/topics/foo/index.md", "/kb/topics/foo/owners.json"}) {
		t.Fatalf("draft %+v", d)
	}
	if got := eventsFor(e, r.DraftID); !slices.Equal(got, []string{string(core.EventChangesetMerged)}) {
		t.Fatalf("events %v", got)
	}
	var payload []byte
	must(t, e.pool.QueryRow(e.ctx, `SELECT payload FROM outbox WHERE type = 'changeset.merged'`).Scan(&payload))
	var p struct {
		Draft struct{ ID string } `json:"draft"`
	}
	must(t, json.Unmarshal(payload, &p))
	if p.Draft.ID != r.DraftID {
		t.Fatalf("changeset.merged payload %s", payload)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action IN ('draft.create', 'draft.changes', 'draft.merge')`); n != 0 {
		t.Fatalf("%d draft audit rows", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'commit' AND target = 'main@1' AND idem_key = 'wq-1'`); n != 1 {
		t.Fatalf("%d commit audit rows", n)
	}
	var rev int
	var ik string
	must(t, e.pool.QueryRow(e.ctx, `SELECT rev, idem_key FROM draft_revisions WHERE draft_id = $1`, r.DraftID).Scan(&rev, &ik))
	if rev != 1 || ik != "wq-1" {
		t.Fatalf("revision %d %q", rev, ik)
	}
}

// Someone changed the file after base on other lines: the commit merges
// automatically and reports the file in auto_merged.
func TestCommitAutoMerge(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a, other := e.agent("/kb/"), e.agent("/kb/")
	e.commit(other, put("/kb/log.md", "a\n"))
	e.commit(other, modify("/kb/log.md", h("a\n"), "a\nb\n"))
	r, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Base: "main@1", Message: "append", Changes: []core.Change{modify("/kb/log.md", h("a\n"), "a\nc\n")}})
	must(t, err)
	if r.Seq != 3 || len(r.AutoMerged) != 1 || r.AutoMerged[0].Path != "/kb/log.md" || r.AutoMerged[0].WithSeq != 2 {
		t.Fatalf("auto merge %+v", r)
	}
	if got := e.read(a, "main", "/kb/log.md"); string(got.Content) != "a\nb\nc\n" {
		t.Fatalf("merged content %q", got.Content)
	}
}

// copy_from is the other accepted content source.
func TestCommitCopyFrom(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/a.md", "a\n"))
	r, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "copy", Changes: []core.Change{
		{Path: "/kb/b.md", Op: core.OpAdd, CopyFrom: &core.CopySource{Path: "/kb/a.md", Version: "main@1"}}}})
	must(t, err)
	if r.Seq != 2 {
		t.Fatalf("result %+v", r)
	}
	if got := e.read(a, "main", "/kb/b.md"); string(got.Content) != "a\n" {
		t.Fatalf("copied %q", got.Content)
	}
}

// The same line changed after base: 409 MERGE_CONFLICT with the draft id
// and state. keep_draft leaves the temporary draft conflicted, to be
// resolved and submitted like any draft; abandon closes it and points at
// restore, and after a restore the conflicts are there to resolve. The
// conflict is the stored result and one "commit" audit row with the
// draft's state.
func TestCommitConflictFinished(t *testing.T) {
	for _, abandon := range []bool{false, true} {
		t.Run(fmt.Sprintf("abandon=%v", abandon), func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			a, other := e.agent("/kb/"), e.agent("/kb/")
			e.commit(other, put("/kb/state.md", "a\n"))
			e.commit(other, modify("/kb/state.md", h("a\n"), "b\n"))
			idem := commitIdem(e, "conflict")
			req := core.CommitRequest{Base: "main@1", Message: "same line", Idem: idem, Changes: []core.Change{modify("/kb/state.md", h("a\n"), "c\n")}}
			want, wantNext := core.DraftConflicted, "hum conflicts "
			if abandon {
				req.OnConflict, want, wantNext = core.CommitAbandon, core.DraftAbandoned, "hum draft restore "
			}
			_, err := e.svc.Commit(e.ctx, a, req)
			ce := wantCode(t, err, apierr.MergeConflict)
			det := ce.Details.(*core.ConflictDetails)
			if det.DraftID == "" || det.DraftState != want || len(det.Conflicts) != 1 || det.Conflicts[0].Path != "/kb/state.md" || det.Against != "main@2" {
				t.Fatalf("details %+v", det)
			}
			if len(ce.Next) == 0 || ce.Next[0] != wantNext+det.DraftID {
				t.Fatalf("next %v", ce.Next)
			}
			if st, status, body := idemRow(e, idem); st != 2 || status != 409 || !strings.Contains(body, "MERGE_CONFLICT") {
				t.Fatalf("idempotency record %d %d %s", st, status, body)
			}
			if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'commit' AND target = $1 AND error_code = 'MERGE_CONFLICT' AND detail->>'draft_state' = $2`,
				"draft/"+det.DraftID, wState(want)); n != 1 {
				t.Fatalf("%d audit rows", n)
			}
			d, err := e.svc.GetDraft(e.ctx, a, det.DraftID)
			must(t, err)
			if d.Conflicts != 1 {
				t.Fatalf("draft %+v", d)
			}
			if abandon {
				rd, err := e.svc.Restore(e.ctx, a, d.ID, nil)
				must(t, err)
				if rd.State != core.DraftOpen || rd.Conflicts != 1 {
					t.Fatalf("restored %+v", rd)
				}
				cd, err := e.svc.Conflicts(e.ctx, a, d.ID)
				must(t, err)
				if len(cd.Conflicts) != 1 || cd.Conflicts[0].Path != "/kb/state.md" {
					t.Fatalf("conflicts after restore %+v", cd)
				}
				d = rd
			}
			res, err := e.svc.Resolve(e.ctx, a, core.ResolveRequest{DraftID: d.ID, ExpectedRev: d.Rev,
				Resolutions: []core.Resolution{{Path: "/kb/state.md", Take: core.TakeContent, Content: []byte("b\nc\n")}}})
			must(t, err)
			m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.ID, Rev: res.Rev})
			must(t, err)
			if m.Seq != 3 {
				t.Fatalf("submit after resolve %+v", m)
			}
			cs, err := e.svc.Changeset(e.ctx, a, "main", 3)
			must(t, err)
			if cs.Message != "same line" {
				t.Fatalf("message %q", cs.Message)
			}
		})
	}
}

// Keys: write and merge are both needed, on every path and under the
// write policy; a denied commit opens nothing and is one "commit" audit
// row.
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
	if head(e) != 0 {
		t.Fatalf("head %d", head(e))
	}
}
