package pgcore

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// commitIdem reserves an idempotency placeholder for POST /commit the way
// internal/api does and returns the Idempotency core gets. Encode stores the
// draft id, seq and unchanged of a CommitResult, or the error code.
func (e *env) commitIdem(c core.Caller, key string) *core.Idempotency {
	e.t.Helper()
	scope := sha256.Sum256([]byte(c.Principal + "\nPOST\n/api/v1/commit\n" + key))
	_, err := e.pool.Exec(e.ctx, `INSERT INTO idempotency_keys (scope_hash, principal, method, route, idem_key, request_sha256, state, locked_until, created_at)
	  VALUES ($1, $2, 'POST', '/api/v1/commit', $3, $1, 1, now() + interval '1 minute', now())`, scope[:], c.Principal, key)
	must(e.t, err)
	return &core.Idempotency{Key: key, ScopeHash: scope[:], Encode: func(result any, err error) (int, []byte, error) {
		if err != nil {
			code := coreCode(err)
			return apierr.HTTPStatus(code), []byte(`{"error":{"code":"` + string(code) + `"}}`), nil
		}
		r := result.(core.CommitResult)
		return 200, []byte(fmt.Sprintf(`{"draft_id":%q,"seq":%d,"unchanged":%t}`, r.DraftID, r.Seq, r.Unchanged)), nil
	}}
}

func (e *env) idemRow(idem *core.Idempotency) (state, status int, body string) {
	e.t.Helper()
	var b []byte
	var st *int
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT state, status_code, response FROM idempotency_keys WHERE scope_hash = $1`, idem.ScopeHash).Scan(&state, &st, &b))
	if st != nil {
		status = *st
	}
	return state, status, string(b)
}

func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	must(e.t, e.pool.QueryRow(e.ctx, sql, args...).Scan(&n))
	return n
}

func (e *env) head() int64 {
	e.t.Helper()
	var h int64
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT head_seq FROM refs WHERE ref_id = 1`).Scan(&h))
	return h
}

// eventTypes lists the outbox event types about a draft, oldest first.
func (e *env) eventTypes(draftID string) []string {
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
	must(e.t, rows.Err())
	return out
}

func (e *env) auditActions(target string) []string {
	e.t.Helper()
	rows, err := e.pool.Query(e.ctx, `SELECT action FROM audit_log WHERE target LIKE $1 ORDER BY id`, target)
	must(e.t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		must(e.t, rows.Scan(&s))
		out = append(out, s)
	}
	must(e.t, rows.Err())
	return out
}

// directCommit runs POST /commit and fails the test on error.
func (e *env) directCommit(c core.Caller, req core.CommitRequest) core.CommitResult {
	e.t.Helper()
	r, err := e.svc.Commit(e.ctx, c, req)
	if err != nil {
		e.t.Fatalf("commit: %v", err)
	}
	return r
}

// Acceptance (#84): one POST /commit merges two files, main moves by one,
// the changeset message is the commit message, the temporary draft is kind
// commit, only changeset.merged (with the draft id) is sent, one audit row
// "commit" and the result is stored under the key.
func TestCommitMergesOnce(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	svc := e.agent("/kb/")
	idem := e.commitIdem(svc, "wq-1")
	r := e.directCommit(svc, core.CommitRequest{Message: "kb: register design doc", Ticket: "HUM-12", Idem: idem,
		Changes: []core.Change{put("/kb/topics/foo/owners.json", "{}\n"), put("/kb/topics/foo/index.md", "# foo\n")}})
	if r.Seq != 1 || r.Unchanged || r.Ref != "main" || r.DraftID == "" || r.ChangesetHash == (core.Hash{}) || r.Attempts != 1 {
		t.Fatalf("result %+v", r)
	}
	if e.head() != 1 {
		t.Fatalf("head %d", e.head())
	}
	cs, err := e.svc.Changeset(e.ctx, svc, "main", 1)
	must(t, err)
	if cs.Message != "kb: register design doc" || cs.DraftID != r.DraftID || cs.FileCount != 2 {
		t.Fatalf("changeset %+v", cs)
	}
	d, err := e.svc.GetDraft(e.ctx, svc, r.DraftID)
	must(t, err)
	if d.Kind != core.DraftCommit || d.State != core.DraftMerged || d.Title != "kb: register design doc" || d.Ticket != "HUM-12" || d.MergedSeq != 1 ||
		!slices.Equal(d.Paths, []string{"/kb/topics/foo/index.md", "/kb/topics/foo/owners.json"}) {
		t.Fatalf("draft %+v", d)
	}
	if got := e.eventTypes(r.DraftID); !slices.Equal(got, []string{string(core.EventChangesetMerged)}) {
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
	if got := e.auditActions("%"); slices.Contains(got, "draft.create") || slices.Contains(got, "draft.changes") || slices.Contains(got, "draft.merge") ||
		e.count(`SELECT count(*) FROM audit_log WHERE action = 'commit' AND target = 'main@1' AND idem_key = 'wq-1'`) != 1 {
		t.Fatalf("audit %v", got)
	}
	state, status, body := e.idemRow(idem)
	if want := fmt.Sprintf(`{"draft_id":%q,"seq":1,"unchanged":false}`, r.DraftID); state != 2 || status != 200 || body != want {
		t.Fatalf("idem row %d %d %s", state, status, body)
	}
	var rev int
	var ik string
	must(t, e.pool.QueryRow(e.ctx, `SELECT rev, idem_key FROM draft_revisions WHERE draft_id = $1`, r.DraftID).Scan(&rev, &ik))
	if rev != 1 || ik != "wq-1" {
		t.Fatalf("revision %d %q", rev, ik)
	}
}

// A crash (humd exits) after each of the three steps: the retry with the
// same key finds the same temporary draft, main moves once, the result is
// the same as a run without a crash, and a further call adds nothing.
func TestCommitRetryAfterCrash(t *testing.T) {
	for _, point := range []string{commitPointOpened, commitPointWritten, commitPointMerge} {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			e.repo("kb")
			svc := e.agent("/kb/")
			crash := errors.New("humd exited at " + point)
			armed := true
			e.svc.commitHook = func(p string) error {
				if p == point && armed {
					armed = false
					return crash
				}
				return nil
			}
			idem := e.commitIdem(svc, "wq-"+point)
			req := core.CommitRequest{Message: "kb: timeline", Idem: idem, Changes: []core.Change{put("/kb/t.md", "a\n"), put("/kb/u.md", "b\n")}}
			first, err := e.svc.Commit(e.ctx, svc, req)
			if !errors.Is(err, crash) {
				t.Fatalf("first call: %v", err)
			}
			if e.head() != 0 {
				t.Fatalf("head after crash %d", e.head())
			}
			if st, _, _ := e.idemRow(idem); st != 1 {
				t.Fatalf("idem row finished after a crash: %d", st)
			}
			r := e.directCommit(svc, req)
			if r.DraftID != first.DraftID || r.Seq != 1 || r.Unchanged {
				t.Fatalf("retry %+v, first draft %s", r, first.DraftID)
			}
			// merged: the draft let go of the key's scope (B2)
			if n := e.count(`SELECT count(*) FROM drafts WHERE kind = 2 AND commit_scope IS NULL AND commit_request IS NULL`); n != 1 {
				t.Fatalf("%d temporary drafts out of the commit", n)
			}
			if n := e.count(`SELECT count(*) FROM drafts`); n != 1 {
				t.Fatalf("%d drafts", n)
			}
			if n := e.count(`SELECT count(*) FROM draft_revisions WHERE draft_id = $1`, r.DraftID); n != 1 {
				t.Fatalf("%d revisions", n)
			}
			if st, status, _ := e.idemRow(idem); st != 2 || status != 200 {
				t.Fatalf("idem row %d %d", st, status)
			}
			// What core does if the call reaches it again (the API replays
			// the stored reply instead): IDEM_IN_PROGRESS, nothing new.
			_, err = e.svc.Commit(e.ctx, svc, req)
			wantCode(t, err, apierr.IdemInProgress)
			if e.head() != 1 || e.count(`SELECT count(*) FROM changesets`) != 1 || e.count(`SELECT count(*) FROM drafts`) != 1 {
				t.Fatalf("head %d", e.head())
			}
			if got := e.eventTypes(r.DraftID); !slices.Equal(got, []string{string(core.EventChangesetMerged)}) {
				t.Fatalf("events %v", got)
			}
		})
	}
}
