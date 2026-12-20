package pgcore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// POST /commit (7.8, #84, DECISIONS D44): open a temporary draft, write the
// changes, merge. Three transactions; drafts.commit_scope ties the draft to
// the request's idempotency record so a retry after a crash resumes instead
// of opening a second draft.

// commitRun marks a merge as the last step of a commit. A nil *commitRun is
// a plain merge; its methods are nil-safe.
type commitRun struct {
	onConflict core.OnConflict
	hook       func(point string) error
}

// Crash points a test hook can fail at (Service.commitHook).
const (
	commitPointOpening = "opening" // no draft found for the scope, about to insert one
	commitPointOpened  = "opened"  // the temporary draft is committed, nothing written
	commitPointWritten = "written" // the revision is committed, not merged
	commitPointMerge   = "merge"   // the merge decided everything, before its transaction
)

func (r *commitRun) abandons() bool { return r != nil && r.onConflict == core.OnConflictAbandon }

// action is the audit action of the merge's single audit row.
func (r *commitRun) action() string {
	if r == nil {
		return "draft.merge"
	}
	return "commit"
}

// result is what the merge stores as the idempotent reply.
func (r *commitRun) result(m core.MergeResult, draftID string) any {
	if r == nil {
		return m
	}
	return core.CommitResult{MergeResult: m, DraftID: draftID}
}

func (r *commitRun) point(name string) error {
	if r == nil || r.hook == nil {
		return nil
	}
	return r.hook(name)
}

func (s *Service) Commit(ctx context.Context, c core.Caller, req core.CommitRequest) (core.CommitResult, error) {
	r, err := s.commit(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "commit", "main", req.Idem, err)
	}
	return r, err
}

func (s *Service) commit(ctx context.Context, c core.Caller, req core.CommitRequest) (core.CommitResult, error) {
	var res core.CommitResult
	if err := denied(auth.CheckOp(scopeOf(c), auth.OpWrite)); err != nil {
		return res, err
	}
	if !hasOp(c, core.OpMerge) {
		e := denied(auth.CheckOp(scopeOf(c), auth.OpMerge)).(*core.Error)
		e.Code = apierr.MergeNotAllowed
		return res, e
	}
	if req.Ref != "" && req.Ref != "main" {
		return res, cerrf(apierr.InvalidArgument, "ref %q is not supported (POST /commit writes to main)", req.Ref)
	}
	cr := &commitRun{onConflict: req.OnConflict, hook: s.commitHook}
	switch req.OnConflict {
	case "":
		cr.onConflict = core.OnConflictKeepDraft
	case core.OnConflictKeepDraft, core.OnConflictAbandon:
	default:
		return res, cerrf(apierr.InvalidArgument, "on_conflict %q is not keep_draft or abandon", req.OnConflict)
	}
	if strings.TrimSpace(req.Message) == "" {
		return res, cerr(apierr.InvalidArgument, "message is required: it becomes the changeset message")
	}
	if len(req.Changes) == 0 {
		return res, cerr(apierr.InvalidArgument, "no changes")
	}
	var scope []string
	for _, ch := range req.Changes {
		if ch.NewBlob != nil {
			return res, cerrf(apierr.InvalidArgument, "%s: POST /commit takes only content_b64 (up to 1 MB) and copy_from, not new_blob; "+
				"for larger files open a draft, upload, write the changes and merge it", ch.Path)
		}
		if ch.Resolve {
			return res, cerrf(apierr.InvalidArgument, "%s: resolve does not apply to POST /commit", ch.Path)
		}
		p, err := normPath(ch.Path, false)
		if err != nil {
			return res, err
		}
		if !slices.Contains(scope, p) {
			scope = append(scope, p)
		}
	}
	slices.Sort(scope)
	// Nothing is created for a key that could not finish (#84).
	if err := needWrite(c, scope...); err != nil {
		return res, err
	}
	repos, err := s.loadRepos(ctx, s.pool)
	if err != nil {
		return res, err
	}
	if err := requireRepos(repos, scope); err != nil {
		return res, err
	}

	// 1 find or open the temporary draft
	d, err := s.commitDraft(ctx, c, req, scope, commitRequestHash(req, cr.onConflict))
	if err != nil {
		return res, err
	}
	res.DraftID = d.id
	if err := cr.point(commitPointOpened); err != nil {
		return res, err
	}

	// 2 write, unless an earlier attempt did
	if d.rev == 0 {
		if _, err := s.writeChanges(ctx, c, core.WriteChangesRequest{DraftID: d.id, ExpectedRev: 0, Message: req.Message,
			Changes: req.Changes, Idem: req.Idem}, true); err != nil {
			return res, s.commitFailed(ctx, d.id, req.Idem, err)
		}
		if err := cr.point(commitPointWritten); err != nil {
			return res, err
		}
		if d, err = s.loadDraft(ctx, s.pool, d.id, false); err != nil {
			return res, err
		}
	}

	// 3 merge
	m, err := s.merge(ctx, c, core.MergeRequest{DraftID: d.id, Rev: d.rev, Idem: req.Idem}, cr)
	if err != nil {
		if coreCode(err) == apierr.MergeConflict {
			return res, err // the draft is conflicted or abandoned already
		}
		return res, s.commitFailed(ctx, d.id, req.Idem, err)
	}
	res.MergeResult = m
	return res, nil
}

// commitRequestHash is the sha256 of the canonical commit request, kept in
// drafts.commit_request while the commit is in flight. A retry whose body
// differs (the idempotency record expired or was released, and the key was
// reused for other content) must not resume the old temporary draft.
func commitRequestHash(req core.CommitRequest, on core.OnConflict) []byte {
	type canon struct {
		Ref, Base, Message, Ticket string
		OnConflict                 core.OnConflict
		Changes                    []core.Change
	}
	b, err := json.Marshal(canon{Ref: "main", Base: req.Base, Message: req.Message, Ticket: req.Ticket, OnConflict: on, Changes: req.Changes})
	if err != nil {
		panic("pgcore: encode commit request: " + err.Error()) // plain data, cannot fail
	}
	sum := sha256.Sum256(b)
	return sum[:]
}

// errCommitBusy is the non-final answer when another attempt with the same
// idempotency key is working on the temporary draft (its lease was taken
// over) or has finished. The client's retry gets the stored result.
func errCommitBusy(id string) error {
	return cerrf(apierr.IdemInProgress, "another request with this idempotency key is working on temporary draft %s or has finished; retry to get its result", id)
}

// commitDraft returns the temporary draft of this request, open and in
// flight: the one an earlier attempt with the same idempotency scope and
// the same request opened, or a new one. A new draft sends no
// draft.created and writes no audit row (#84).
func (s *Service) commitDraft(ctx context.Context, c core.Caller, req core.CommitRequest, scope []string, reqHash []byte) (draftRow, error) {
	var key []byte
	if req.Idem != nil && len(req.Idem.ScopeHash) > 0 {
		key = req.Idem.ScopeHash
		if d, ok, err := s.findCommitDraft(ctx, key, reqHash); err != nil || ok {
			return d, err
		}
		// The key's result is stored already (core is called again only
		// without the API, which replays the result): open nothing.
		if req.Idem.Encode != nil {
			var st int16
			err := s.pool.QueryRow(ctx, `SELECT state FROM idempotency_keys WHERE scope_hash = $1`, key).Scan(&st)
			if err != nil && !isNoRows(err) {
				return draftRow{}, internal(err, "read idempotency record")
			}
			if err == nil && st == 2 {
				return draftRow{}, cerr(apierr.IdemInProgress, "another request with this idempotency key already finished; retry to get its result")
			}
		}
	}
	if s.commitHook != nil {
		if err := s.commitHook(commitPointOpening); err != nil {
			return draftRow{}, err
		}
	}
	ticket := c.Ticket
	if ticket == "" {
		ticket = req.Ticket
	}
	now := s.now()
	id := s.ids.New("d")
	err := s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		_, head, err := s.refByName(ctx, tx, "main")
		if err != nil {
			return err
		}
		base, from, err := mainBase(req.Base, head.HeadSeq)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, rev, state, title, owner, key_id,
		    agent_session, agent_runtime, agent_model, ticket, last_active_at, expires_at, created_at, updated_at, kind, commit_scope, commit_request)
		  VALUES ($1, $2, $3, $4, 0, 1, $5, $6, $7, $8, $9, $10, $11, $12, $13, $12, $12, 2, $14, $15)`,
			id, mainRefID, base, from, req.Message, c.Principal, c.KeyID, nullStr(c.AgentSession), nullStr(c.AgentRuntime),
			nullStr(c.AgentModel), nullStr(ticket), now, now.Add(core.DraftTTL), key, reqHash); err != nil {
			return err
		}
		for _, p := range scope {
			if _, err := tx.Exec(ctx, `INSERT INTO draft_scopes (draft_id, prefix) VALUES ($1, $2)`, id, p); err != nil {
				return internal(err, "insert draft scope")
			}
		}
		return nil
	})
	if isUniqueViolation(err) && key != nil {
		// Another attempt with the same scope (behind the API: the same
		// body) got there first; go on with its draft.
		d, ok, ferr := s.findCommitDraft(ctx, key, reqHash)
		if ferr == nil && !ok {
			ferr = errCommitBusy("")
		}
		return d, ferr
	}
	if err != nil {
		return draftRow{}, internal(err, "insert temporary draft")
	}
	return s.loadDraft(ctx, s.pool, id, false)
}

// findCommitDraft finds the in-flight temporary draft of an idempotency
// scope. Every way out of the commit (merged, unchanged, conflicted,
// abandoned, expired) clears commit_scope in the same transaction, so a
// draft found here is open. One whose recorded request differs from this
// one belongs to an earlier request with the same key that never got a
// final result (its idempotency record expired, or was released after a
// non-final error): it is not resumed but let go (scope cleared, abandoned
// so it does not sit hidden for 14 days; restorable as usual) and ok is
// false, so the caller opens a new draft.
func (s *Service) findCommitDraft(ctx context.Context, key, reqHash []byte) (draftRow, bool, error) {
	var id string
	var state int16
	var rh []byte
	err := s.pool.QueryRow(ctx, `SELECT draft_id, state, commit_request FROM drafts WHERE commit_scope = $1 AND kind = 2`, key).Scan(&id, &state, &rh)
	if isNoRows(err) {
		return draftRow{}, false, nil
	}
	if err != nil {
		return draftRow{}, false, internal(err, "find temporary draft")
	}
	if core.DraftState(state) != core.DraftOpen || !bytes.Equal(rh, reqHash) {
		if _, err := s.pool.Exec(ctx, `UPDATE drafts SET commit_scope = NULL, commit_request = NULL,
		    state = CASE WHEN state = 1 THEN 6 ELSE state END,
		    closed_at = CASE WHEN state = 1 THEN $3 ELSE closed_at END, updated_at = $3
		  WHERE draft_id = $1 AND commit_scope = $2`, id, key, s.now()); err != nil {
			return draftRow{}, false, internal(err, "release temporary draft")
		}
		return draftRow{}, false, nil
	}
	d, err := s.loadDraft(ctx, s.pool, id, false)
	return d, err == nil, err
}

// mainBase resolves "" | "main" | "main@N" against main's head.
func mainBase(b string, head int64) (int64, int16, error) {
	switch {
	case b == "" || b == "main":
		return head, int16(core.BaseMainHead), nil
	case strings.HasPrefix(b, "main@"):
		n, err := strconv.ParseInt(strings.TrimPrefix(b, "main@"), 10, 64)
		if err != nil || n < 0 || n > head {
			return 0, 0, cerrf(apierr.InvalidArgument, "base %q is not a version of main (head is main@%d)", b, head)
		}
		return n, int16(core.BaseExplicit), nil
	}
	return 0, 0, cerrf(apierr.InvalidArgument, "base %q is not supported (use main or main@N)", b)
}

// commitFailed handles an error of the write or merge step and returns
// what the commit answers:
//
//   - REV_MISMATCH, DRAFT_CLOSED: another attempt with the same key moved
//     the draft (it took over the lease). The draft is that attempt's to
//     finish, so it is left alone and the answer is the non-final
//     IDEM_IN_PROGRESS; the retry gets the stored result.
//   - IDEM_IN_PROGRESS: another attempt stored the key's result first and
//     this transaction rolled back. If the key is done and this draft is
//     still in flight under it, the draft is a leftover of the race and is
//     abandoned.
//   - Any other final error (stored as the idempotent reply): the draft is
//     abandoned so it does not sit open for 14 days.
//   - Retryable errors (REF_MOVED, 5xx, ...) keep the draft for the retry.
//
// The draft was never announced, so nothing here sends an event.
func (s *Service) commitFailed(ctx context.Context, id string, idem *core.Idempotency, cause error) error {
	switch coreCode(cause) {
	case apierr.RevMismatch, apierr.DraftClosed:
		return errCommitBusy(id)
	case apierr.IdemInProgress:
		if idem != nil && len(idem.ScopeHash) > 0 {
			s.dropCommitDraft(ctx, id, ` AND commit_scope = $3 AND EXISTS (SELECT 1 FROM idempotency_keys WHERE scope_hash = $3 AND state = 2)`, idem.ScopeHash)
		}
		return cause
	}
	if finalOutcome(apierr.HTTPStatus(coreCode(cause)), cause) {
		s.dropCommitDraft(ctx, id, ``)
	}
	return cause
}

// dropCommitDraft abandons a temporary draft that is still in flight and
// lets go of its idempotency scope. extra narrows the update ($3 on).
func (s *Service) dropCommitDraft(ctx context.Context, id, extra string, args ...any) {
	now := s.now()
	_, _ = s.pool.Exec(context.WithoutCancel(ctx), `UPDATE drafts SET state = 6, closed_at = $2, updated_at = $2, commit_scope = NULL, commit_request = NULL
	  WHERE draft_id = $1 AND kind = 2 AND state = 1 AND commit_request IS NOT NULL`+extra, append([]any{id, now}, args...)...)
}
