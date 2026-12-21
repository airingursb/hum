package pgcore

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// commitIdem reserves an idempotency placeholder the way the HTTP layer
// does and returns the core.Idempotency for it. Its Encode stores the
// result type it gets, so a test can tell a CommitResult from a
// MergeResult.
func commitIdem(e *env, key string) *core.Idempotency {
	e.t.Helper()
	scope := sha256.Sum256([]byte("app:bot\nPOST\n/api/v1/commit\n" + key))
	_, err := e.pool.Exec(e.ctx, `INSERT INTO idempotency_keys (scope_hash, principal, method, route, idem_key, request_sha256, state, locked_until, created_at)
	  VALUES ($1, 'app:bot', 'POST', '/api/v1/commit', $2, $1, 1, now() + interval '1 minute', now())`, scope[:], key)
	must(e.t, err)
	return &core.Idempotency{Key: key, ScopeHash: scope[:], Encode: func(result any, err error) (int, []byte, error) {
		if err != nil {
			return apierr.HTTPStatus(coreCode(err)), []byte(`{"error":"` + string(coreCode(err)) + `"}`), nil
		}
		r := result.(core.CommitResult)
		b, _ := json.Marshal(map[string]any{"seq": r.Seq, "draft_id": r.DraftID, "unchanged": r.Unchanged})
		return 200, b, nil
	}}
}

func idemRow(e *env, idem *core.Idempotency) (state, status int, body string) {
	e.t.Helper()
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT state, COALESCE(status_code, 0), COALESCE(convert_from(response, 'UTF8'), '') FROM idempotency_keys WHERE scope_hash = $1`,
		idem.ScopeHash).Scan(&state, &status, &body))
	return
}

func head(e *env) int64 {
	e.t.Helper()
	var h int64
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT head_seq FROM refs WHERE ref_id = 1`).Scan(&h))
	return h
}

// eventsFor lists the outbox event types about one draft, oldest first.
func eventsFor(e *env, draftID string) []string {
	e.t.Helper()
	rows, err := e.pool.Query(e.ctx, `SELECT type FROM outbox WHERE draft_id = $1 ORDER BY event_id`, draftID)
	must(e.t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		must(e.t, rows.Scan(&s))
		out = append(out, s)
	}
	return out
}

func auditFor_(e *env, draftID string) []string {
	e.t.Helper()
	rows, err := e.pool.Query(e.ctx, `SELECT action FROM audit_log WHERE target = 'draft/'||$1 OR detail->>'draft' = $1 ORDER BY id`, draftID)
	must(e.t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		must(e.t, rows.Scan(&s))
		out = append(out, s)
	}
	return out
}

func TestCommitMerges(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	idem := commitIdem(e, "k1")
	r, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "kb: register\n\nlonger body", Changes: []core.Change{put("/kb/a.md", "a\n")}, Idem: idem})
	must(t, err)
	if r.Seq != 1 || r.Unchanged || r.DraftID == "" {
		t.Fatalf("result %+v", r)
	}
	if got := string(e.read(a, "main", "/kb/a.md").Content); got != "a\n" {
		t.Fatalf("content %q", got)
	}
	d, err := e.svc.GetDraft(e.ctx, a, r.DraftID)
	must(t, err)
	if d.Kind != core.DraftCommit || d.State != core.DraftMerged || d.MergedSeq != 1 || d.Title != "kb: register" {
		t.Fatalf("draft %+v", d)
	}
	var msg string
	must(t, e.pool.QueryRow(e.ctx, `SELECT message FROM changesets WHERE seq = 1`).Scan(&msg))
	if msg != "kb: register\n\nlonger body" {
		t.Fatalf("changeset message %q", msg)
	}
	// D45: only changeset.merged; one "commit" audit row
	if got := eventsFor(e, r.DraftID); !slices.Equal(got, []string{"changeset.merged"}) {
		t.Fatalf("events %v", got)
	}
	if got := auditFor_(e, r.DraftID); !slices.Equal(got, []string{"commit"}) {
		t.Fatalf("audit %v", got)
	}
	if st, status, body := idemRow(e, idem); st != 2 || status != 200 || body != fmt.Sprintf(`{"draft_id":"%s","seq":1,"unchanged":false}`, r.DraftID) {
		t.Fatalf("idem %d %d %s", st, status, body)
	}
	page, err := e.svc.ListDrafts(e.ctx, a, core.ListDraftsRequest{States: []core.DraftState{core.DraftMerged}})
	must(t, err)
	if len(page.Drafts) != 0 {
		t.Fatalf("merged temporary draft listed by default: %+v", page.Drafts)
	}

	// the same content again: unchanged, no changeset (7.14)
	r2, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "again", Changes: []core.Change{modify("/kb/a.md", h("a\n"), "a\n")}, Idem: commitIdem(e, "k2")})
	must(t, err)
	if !r2.Unchanged || r2.Seq != 1 || head(e) != 1 {
		t.Fatalf("unchanged result %+v head %d", r2, head(e))
	}
}

func TestCommitRefusals(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	nb := h("x")
	cases := []struct {
		name string
		c    core.Caller
		req  core.CommitRequest
		code apierr.Code
	}{
		{"new_blob", a, core.CommitRequest{Message: "m", Changes: []core.Change{{Path: "/kb/a.md", Op: core.OpAdd, NewBlob: &nb}}}, apierr.BlobMissing},
		{"resolve", a, core.CommitRequest{Message: "m", Changes: []core.Change{{Path: "/kb/a.md", Op: core.OpAdd, Content: []byte("a"), Resolve: true}}}, apierr.InvalidArgument},
		{"no merge op", e.writer("/kb/"), core.CommitRequest{Message: "m", Changes: []core.Change{put("/kb/a.md", "a\n")}}, apierr.MergeNotAllowed},
		{"outside the key", a, core.CommitRequest{Message: "m", Changes: []core.Change{put("/other/a.md", "a\n")}}, apierr.PathForbidden},
		{"other ref", a, core.CommitRequest{Ref: "dev", Message: "m", Changes: []core.Change{put("/kb/a.md", "a\n")}}, apierr.InvalidArgument},
		{"no message", a, core.CommitRequest{Message: " \n", Changes: []core.Change{put("/kb/a.md", "a\n")}}, apierr.InvalidArgument},
		{"bad base", a, core.CommitRequest{Base: "main@9", Message: "m", Changes: []core.Change{put("/kb/a.md", "a\n")}}, apierr.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.svc.Commit(e.ctx, tc.c, tc.req)
			wantCode(t, err, tc.code)
		})
	}
	var n int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM drafts`).Scan(&n))
	if n != 0 || head(e) != 0 {
		t.Fatalf("refusals left %d drafts, head %d", n, head(e))
	}
}

// A write that fails for good (BASE_MISMATCH) abandons the temporary draft
// and stores the error with it; main does not move.
func TestCommitBaseMismatch(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/a.md", "a\n"))
	idem := commitIdem(e, "k1")
	_, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "m", Changes: []core.Change{modify("/kb/a.md", h("not a"), "b\n")}, Idem: idem})
	wantCode(t, err, apierr.BaseMismatch)
	if st, status, _ := idemRow(e, idem); st != 2 || status != 409 {
		t.Fatalf("idem %d %d", st, status)
	}
	page, err := e.svc.ListDrafts(e.ctx, a, core.ListDraftsRequest{Kind: core.DraftCommit, States: []core.DraftState{core.DraftAbandoned}})
	must(t, err)
	if len(page.Drafts) != 1 || head(e) != 1 {
		t.Fatalf("abandoned temporary drafts %+v head %d", page.Drafts, head(e))
	}
	if got := auditFor_(e, page.Drafts[0].ID); !slices.Equal(got, []string{"commit"}) {
		t.Fatalf("audit %v", got)
	}
	if got := eventsFor(e, page.Drafts[0].ID); len(got) != 0 {
		t.Fatalf("events %v", got)
	}
}

// base_blob is checked against base; a later change to the same file on
// main makes a three-way merge, here a conflict.
func TestCommitConflict(t *testing.T) {
	for _, abandon := range []bool{false, true} {
		t.Run(fmt.Sprintf("abandon=%v", abandon), func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			a := e.agent("/kb/")
			e.commit(a, put("/kb/a.md", "a\n"))
			e.commit(a, modify("/kb/a.md", h("a\n"), "b\n"))
			req := core.CommitRequest{Base: "main@1", Message: "m", Changes: []core.Change{modify("/kb/a.md", h("a\n"), "c\n")}, Idem: commitIdem(e, "k1")}
			want, wantEvents, wantNext := core.DraftConflicted, []string{"draft.conflict"}, "hum conflicts "
			if abandon {
				req.OnConflict = core.CommitAbandon
				want, wantEvents, wantNext = core.DraftAbandoned, []string{"draft.state_changed"}, "hum draft restore "
			}
			_, err := e.svc.Commit(e.ctx, a, req)
			ce := wantCode(t, err, apierr.MergeConflict)
			det := ce.Details.(*core.ConflictDetails)
			if det.DraftState != want || len(det.Conflicts) != 1 {
				t.Fatalf("details %+v", det)
			}
			if len(ce.Next) == 0 || ce.Next[0] != wantNext+det.DraftID {
				t.Fatalf("next %v", ce.Next)
			}
			if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'commit' AND error_code = 'MERGE_CONFLICT' AND detail->>'draft_state' = $1`, wState(want)); n != 1 {
				t.Fatalf("%d conflict audit rows with draft_state %s", n, wState(want))
			}
			d, err := e.svc.GetDraft(e.ctx, a, det.DraftID)
			must(t, err)
			if d.State != want || d.Kind != core.DraftCommit || head(e) != 2 {
				t.Fatalf("draft %+v head %d", d, head(e))
			}
			if got := eventsFor(e, d.ID); !slices.Equal(got, wantEvents) {
				t.Fatalf("events %v", got)
			}
			if st, status, _ := idemRow(e, req.Idem); st != 2 || status != 409 {
				t.Fatalf("idem %d %d", st, status)
			}
			// a kept draft is listed by default and can be finished by hand
			page, err := e.svc.ListDrafts(e.ctx, a, core.ListDraftsRequest{})
			must(t, err)
			if (len(page.Drafts) == 1) == abandon {
				t.Fatalf("default list %+v", page.Drafts)
			}
		})
	}
}

// humd stops after the temporary draft was opened, or after it was
// written: a retry with the same key finds the draft and merges it once.
func TestCommitResumes(t *testing.T) {
	for _, step := range []string{"opened", "written"} {
		t.Run(step, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			a := e.agent("/kb/")
			idem := commitIdem(e, "k1")
			req := core.CommitRequest{Message: "m", Changes: []core.Change{put("/kb/a.md", "a\n")}, Idem: idem}
			scope, err := normScope([]string{"/kb/a.md"})
			must(t, err)
			d, err := e.svc.openCommitDraft(e.ctx, a, req, scope, commitRequestHash(req))
			must(t, err)
			if step == "written" {
				_, err := e.svc.writeChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d.id, Message: "m", Changes: req.Changes,
					Idem: &core.Idempotency{Key: idem.Key, ScopeHash: idem.ScopeHash}}, true)
				must(t, err)
			}
			r, err := e.svc.Commit(e.ctx, a, req)
			must(t, err)
			if r.DraftID != d.id || r.Seq != 1 || head(e) != 1 {
				t.Fatalf("result %+v head %d", r, head(e))
			}
			var n int
			must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM drafts`).Scan(&n))
			if n != 1 {
				t.Fatalf("%d drafts", n)
			}
			if st, status, _ := idemRow(e, idem); st != 2 || status != 200 {
				t.Fatalf("idem %d %d", st, status)
			}
		})
	}
}

// Once the key's record is gone (older than IdempotencyTTL) the key may be
// used again: a new temporary draft is opened. The merged one let go of the
// key when it merged, and so does the second.
func TestCommitKeyReused(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	first, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "m", Changes: []core.Change{put("/kb/a.md", "a\n")}, Idem: commitIdem(e, "k1")})
	must(t, err)
	_, err = e.pool.Exec(e.ctx, `DELETE FROM idempotency_keys`)
	must(t, err)
	second, err := e.svc.Commit(e.ctx, a, core.CommitRequest{Message: "m", Changes: []core.Change{modify("/kb/a.md", h("a\n"), "b\n")}, Idem: commitIdem(e, "k1")})
	must(t, err)
	if second.DraftID == first.DraftID || second.Seq != 2 {
		t.Fatalf("second %+v first %+v", second, first)
	}
	var scoped int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM drafts WHERE commit_scope IS NOT NULL`).Scan(&scoped))
	if scoped != 0 {
		t.Fatalf("%d drafts hold a commit_scope", scoped)
	}
}

// writer is a key with read and write but not merge.
func (e *env) writer(paths ...string) core.Caller {
	e.t.Helper()
	c, _ := e.key(core.IssueKeyRequest{Paths: paths, Ops: []core.Op{core.OpRead, core.OpWrite}})
	return c
}

// The write policy (4.4 CanWrite) is checked before the temporary draft is
// opened, as for POST /drafts: a key below the path's level gets 403
// PATH_FORBIDDEN (no levels told, the level is concealed) and nothing is
// created.
func TestCommitWritePolicy(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.commit(e.agent("/kb/"), put("/kb/a.md", "a\n"))
	e.setPolicy("kb", 1, true, nil, core.PolicyRule{Prefix: "/kb/s/", Level: lv(2)})
	w1 := e.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	_, err := e.svc.Commit(e.ctx, w1, core.CommitRequest{Message: "x", Changes: []core.Change{put("/kb/s/a.md", "a\n")}})
	wantWriteForbidden(t, err, "/kb/s/a.md", nil, nil)
	if n := e.count(`SELECT count(*) FROM drafts WHERE kind = 2`); n != 0 {
		t.Fatalf("%d temporary drafts", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'commit' AND error_code = 'PATH_FORBIDDEN'`); n != 1 {
		t.Fatalf("%d denied audit rows", n)
	}
	r, err := e.svc.Commit(e.ctx, w1, core.CommitRequest{Message: "y", Changes: []core.Change{put("/kb/b.md", "b\n")}})
	must(t, err)
	if r.Seq != 2 {
		t.Fatalf("allowed path %+v", r)
	}
}
