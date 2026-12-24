package pgcore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// Commit is POST /commit (design 7.8, D45): a temporary draft (kind 2) is
// opened, written and merged, each step in its own transaction like the
// three calls it stands for. drafts.commit_scope ties the draft to the
// Idempotency-Key and drafts.commit_request to the request, so a retry
// after a crash goes on where the first try stopped:
//
//   - no draft for the scope: open one;
//   - an open draft at rev 0: write the changes;
//   - an open draft at rev 1 or more: merge it.
//
// Both columns are set only while the commit is in flight: every way out
// of it (merged, unchanged, conflicted, abandoned, expired, abandoned or
// restored by hand) clears them in the same transaction, and every step
// that takes the draft out of "open" also stores the request's final
// result there. A draft found for the scope whose request hash differs
// belongs to an earlier request with the same key that never got a final
// result (its record was released after a retryable error, or expired):
// it is abandoned, not merged, and the request opens a new one. The
// approach follows #210 (sosonawang).
// Crash points a test hook can stop POST /commit at (Service.commitHook).
const (
	commitPointOpening = "opening" // no draft found for the key, about to insert one
	commitPointOpened  = "opened"  // the temporary draft is committed, nothing written
	commitPointWritten = "written" // the revision is committed, not merged
	commitPointMerge   = "merge"   // the merge decided everything, before its transaction
)

// point runs the test hook at a crash point; nil without a hook.
func (s *Service) point(name string) error {
	if s.commitHook == nil {
		return nil
	}
	return s.commitHook(name)
}

func (s *Service) Commit(ctx context.Context, c core.Caller, req core.CommitRequest) (core.CommitResult, error) {
	var audited bool
	r, err := s.commit(ctx, c, req, &audited)
	if err != nil && !audited {
		s.auditDenied(ctx, c, "commit", "draft/-", req.Idem, err)
	}
	return r, err
}

// commit sets *audited when a failed step already wrote the request's
// "commit" audit row (failCommit), so Commit does not add a second one.
func (s *Service) commit(ctx context.Context, c core.Caller, req core.CommitRequest, audited *bool) (core.CommitResult, error) {
	var res core.CommitResult
	if req.Ref != "" && req.Ref != "main" {
		return res, cerrf(apierr.InvalidArgument, "ref %q is not supported in v0.2 (use main)", req.Ref)
	}
	if !hasOp(c, core.OpMerge) {
		e := denied(auth.CheckOp(scopeOf(c), auth.OpMerge)).(*core.Error)
		e.Code = apierr.MergeNotAllowed
		return res, e
	}
	if normMessage(req.Message) == "" {
		return res, cerr(apierr.InvalidArgument, "message is required")
	}
	if len(req.Changes) == 0 {
		return res, cerr(apierr.InvalidArgument, "no changes")
	}
	paths := make([]string, len(req.Changes))
	var missing []core.UploadProbe
	for i, ch := range req.Changes {
		p, err := normPath(ch.Path, false)
		if err != nil {
			return res, err
		}
		paths[i] = p
		if ch.Resolve {
			return res, cerrf(apierr.InvalidArgument, "%s: resolve does not apply to POST /commit (the temporary draft has no conflicts yet)", p)
		}
		// D45: the temporary draft has no uploads, and /commit makes no
		// exception for archived content (that would reopen the probe D41
		// closed).
		if ch.NewBlob != nil && ch.Content == nil {
			missing = append(missing, core.UploadProbe{Path: p, SHA256: *ch.NewBlob})
		}
	}
	if err := needWrite(c, paths...); err != nil {
		return res, err
	}
	// Levels and agent conditions (4.4 CanWrite), as for opening a draft:
	// no temporary draft for paths the key may not write. The write and
	// merge steps check again under the policy they run with.
	snap, err := s.Policy(ctx)
	if err != nil {
		return res, err
	}
	if err := s.checkWrites(c, snap, paths...); err != nil {
		return res, err
	}
	if len(missing) > 0 {
		return res, withDetails(cerrf(apierr.BlobMissing, "POST /commit takes inline content or copy_from only; upload %s through a draft", missing[0].Path),
			&core.BlobMissingDetails{Missing: missing})
	}
	repos, err := s.loadRepos(ctx, s.pool)
	if err != nil {
		return res, err
	}
	if err := requireRepos(repos, paths); err != nil {
		return res, err
	}
	scope, err := normScope(paths)
	if err != nil {
		return res, err
	}

	if err := s.commitKeyDone(ctx, req.Idem); err != nil {
		return res, err
	}
	reqHash := commitRequestHash(req)
	d, found, err := s.findCommitDraft(ctx, c, req.Idem, reqHash, false)
	if err != nil {
		return res, err
	}
	if !found {
		if err := s.point(commitPointOpening); err != nil {
			return res, err
		}
		if d, err = s.openCommitDraft(ctx, c, req, scope, reqHash); err != nil {
			if !errors.Is(err, errCommitRace) {
				return res, err
			}
			// Another request with the key opened its draft between our
			// look-up and insert. With the same body, go on with that
			// draft; with another body it is not ours to let go (the two
			// would abandon each other's drafts), so IDEM_IN_PROGRESS.
			if d, found, err = s.findCommitDraft(ctx, c, req.Idem, reqHash, true); err != nil {
				return res, err
			}
			if !found {
				return res, errCommitBusy("")
			}
		}
	}
	res.DraftID = d.id
	if err := s.point(commitPointOpened); err != nil {
		return res, err
	}
	cm := &commitMode{abandon: req.OnConflict == core.CommitAbandon, message: req.Message, ticket: req.Ticket}
	// The write and merge steps record the key on the revision and the
	// audit row, but only the merge stores the result (saveIdem).
	var stepIdem *core.Idempotency
	if req.Idem != nil {
		stepIdem = &core.Idempotency{Key: req.Idem.Key, ScopeHash: req.Idem.ScopeHash}
	}
	rev := d.rev
	if rev == 0 {
		w, err := s.writeChanges(ctx, c, core.WriteChangesRequest{DraftID: d.id, ExpectedRev: 0, Message: req.Message, Changes: req.Changes, Idem: stepIdem}, true)
		if err != nil {
			return res, s.failCommit(ctx, c, req, d.id, err, audited)
		}
		rev = w.Rev
		if err := s.point(commitPointWritten); err != nil {
			return res, err
		}
	}
	mreq := core.MergeRequest{DraftID: d.id, Rev: rev, Idem: req.Idem}
	m, err := s.merge(ctx, c, mreq, cm)
	if err != nil {
		if coreCode(err) == apierr.MergeConflict {
			return res, err // recorded with its result by recordMergeConflict
		}
		return res, s.failCommit(ctx, c, req, d.id, err, audited)
	}
	res.MergeResult = m
	return res, nil
}

// commitRequestHash is the sha256 of the request as far as it decides
// what is merged, kept in drafts.commit_request while the commit is in
// flight. Behind the API one key always comes with one body while its
// record lives (IDEM_KEY_REUSED otherwise); the hash catches the key
// coming back with another body after the record was released or expired.
func commitRequestHash(req core.CommitRequest) []byte {
	ref := req.Ref
	if ref == "" {
		ref = "main"
	}
	b, err := json.Marshal(struct {
		Ref, Base, Message, Ticket string
		OnConflict                 core.CommitOnConflict
		Changes                    []core.Change
	}{ref, req.Base, req.Message, req.Ticket, req.OnConflict, req.Changes})
	if err != nil {
		panic("pgcore: encode commit request: " + err.Error()) // plain data
	}
	sum := sha256.Sum256(b)
	return sum[:]
}

// commitKeyDone answers IDEM_IN_PROGRESS when the key's result is stored
// already. The API replays a stored result without calling core, so this
// is core called again directly; without it the call would open a
// temporary draft whose merge then fails to store its result and stays
// open for 14 days.
func (s *Service) commitKeyDone(ctx context.Context, idem *core.Idempotency) error {
	if idem == nil || len(idem.ScopeHash) == 0 {
		return nil
	}
	var st int16
	err := s.pool.QueryRow(ctx, `SELECT state FROM idempotency_keys WHERE scope_hash = $1`, idem.ScopeHash).Scan(&st)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return internal(err, "read idempotency record")
	}
	if st == 2 {
		return cerr(apierr.IdemInProgress, "another request with this idempotency key already finished; retry to get its result")
	}
	return nil
}

// findCommitDraft finds the in-flight temporary draft of this
// Idempotency-Key. One with another request hash (or, defensively, one no
// longer open) is let go (releaseCommitDraft). found is then false and the
// caller opens a new draft.
//
// raced is the look-up after losing the insert to another request with the
// key: that request's draft is in flight right now, so one this request
// cannot use is left alone and the answer is IDEM_IN_PROGRESS.
func (s *Service) findCommitDraft(ctx context.Context, c core.Caller, idem *core.Idempotency, reqHash []byte, raced bool) (draftRow, bool, error) {
	if idem == nil || len(idem.ScopeHash) == 0 {
		return draftRow{}, false, nil
	}
	var id string
	var state int16
	var rh []byte
	err := s.pool.QueryRow(ctx, `SELECT draft_id, state, commit_request FROM drafts WHERE commit_scope = $1 AND kind = 2`, idem.ScopeHash).Scan(&id, &state, &rh)
	if err == pgx.ErrNoRows {
		return draftRow{}, false, nil
	}
	if err != nil {
		return draftRow{}, false, internal(err, "find temporary draft")
	}
	if core.DraftState(state) != core.DraftOpen || !bytes.Equal(rh, reqHash) {
		if raced {
			return draftRow{}, false, errCommitBusy(id)
		}
		return draftRow{}, false, s.releaseCommitDraft(ctx, c, idem, id)
	}
	d, err := s.loadDraft(ctx, s.pool, id, false)
	if err != nil {
		return draftRow{}, false, err
	}
	return d, true, nil
}

// releaseCommitDraft lets go of the in-flight temporary draft of an earlier
// request with the same key and another body: commit_scope and
// commit_request are cleared and, if it is still open, it is abandoned
// quietly (it was never announced, so no event; it can be restored like any
// abandoned draft). The abandonment writes one "draft.abandon" audit row in
// the same transaction, by the request that caused it, with the reason
// "request_changed" (D45). Nothing is written when another request let
// the draft go first.
func (s *Service) releaseCommitDraft(ctx context.Context, c core.Caller, idem *core.Idempotency, draftID string) error {
	now := s.now()
	return s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		var was int16
		err := tx.QueryRow(ctx, `WITH old AS (SELECT draft_id, state FROM drafts WHERE draft_id = $1 AND commit_scope = $2 FOR UPDATE)
		  UPDATE drafts d SET commit_scope = NULL, commit_request = NULL,
		    state = CASE WHEN old.state = 1 THEN 6 ELSE old.state END,
		    closed_at = CASE WHEN old.state = 1 THEN $3 ELSE d.closed_at END, updated_at = $3
		  FROM old WHERE d.draft_id = old.draft_id RETURNING old.state`, draftID, idem.ScopeHash, now).Scan(&was)
		if isNoRows(err) {
			return nil // another request with the key let it go first
		}
		if err != nil {
			return internal(err, "release temporary draft")
		}
		if core.DraftState(was) != core.DraftOpen {
			return nil // not in flight any more: only the link went
		}
		a := auditFor(c, now, "draft.abandon", "draft/"+draftID, idem)
		a.Detail = map[string]any{"draft": draftID, "from": wState(core.DraftOpen), "to": wState(core.DraftAbandoned),
			"reason": "request_changed", "kind": "commit"}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
}

// openCommitDraft inserts the temporary draft: no draft.created, no audit
// row, no idempotent result (D45).
func (s *Service) openCommitDraft(ctx context.Context, c core.Caller, req core.CommitRequest, scope []string, reqHash []byte) (draftRow, error) {
	ticket := c.Ticket
	if ticket == "" {
		ticket = req.Ticket
	}
	// Without an idempotency record (core called directly; the API always
	// has one) nobody can resume the commit by key, so the draft is never
	// in flight: no commit_scope and no commit_request, and it is its
	// owner's to write like any draft if the commit stops half-way (D45).
	var commitScope, commitReq []byte
	if req.Idem != nil && len(req.Idem.ScopeHash) > 0 {
		commitScope, commitReq = req.Idem.ScopeHash, reqHash
	}
	// The title is the message's first line, cut to a draft title's 200
	// characters; the changeset gets the whole message.
	title := normMessage(req.Message)
	if i := strings.IndexByte(title, '\n'); i >= 0 {
		title = title[:i]
	}
	if r := []rune(title); len(r) > 200 {
		title = string(r[:200])
	}
	now := s.now()
	id := s.ids.New("d")
	var d draftRow
	err := s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		_, head, err := s.refByName(ctx, tx, "main")
		if err != nil {
			return err
		}
		base, from := head.HeadSeq, int16(core.BaseMainHead)
		switch {
		case req.Base == "" || req.Base == "main":
		case strings.HasPrefix(req.Base, "main@"):
			n, err := strconv.ParseInt(strings.TrimPrefix(req.Base, "main@"), 10, 64)
			if err != nil || n < 0 || n > head.HeadSeq {
				return cerrf(apierr.InvalidArgument, "base %q is not a version of main (head is main@%d)", req.Base, head.HeadSeq)
			}
			base, from = n, int16(core.BaseExplicit)
		default:
			return cerrf(apierr.InvalidArgument, "base %q is not supported (use main or main@N)", req.Base)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, rev, state, title, owner, key_id,
		    agent_session, agent_runtime, agent_model, ticket, last_active_at, expires_at, created_at, updated_at, kind, commit_scope, commit_request)
		  VALUES ($1, $13, $2, $3, 0, 1, $4, $5, $6, $7, $8, $9, $10, $11, $12, $11, $11, 2, $14, $15)`,
			id, base, from, nullStr(title), c.Principal, c.KeyID, nullStr(c.AgentSession), nullStr(c.AgentRuntime),
			nullStr(c.AgentModel), nullStr(ticket), now, now.Add(core.DraftTTL), mainRefID, commitScope, commitReq); err != nil {
			if isUniqueViolation(err) {
				return errCommitRace
			}
			return internal(err, "insert temporary draft")
		}
		for _, p := range scope {
			if _, err := tx.Exec(ctx, `INSERT INTO draft_scopes (draft_id, prefix) VALUES ($1, $2)`, id, p); err != nil {
				return internal(err, "insert draft scope")
			}
		}
		d, err = s.loadDraft(ctx, tx, id, false)
		return err
	})
	return d, err
}

// errCommitRace is openCommitDraft losing drafts_commit_scope to another
// request with the same key.
var errCommitRace = cerr(apierr.IdemInProgress, "another request with this idempotency key opened its temporary draft first; retry to get its result")

// errCommitBusy is the retryable answer when another request with the
// same key is working on the temporary draft (its lease was taken over)
// or has finished with it: a retry gets the stored result.
func errCommitBusy(draftID string) error {
	msg := "another request with this idempotency key is working on its temporary draft or has finished; retry to get its result"
	if draftID != "" {
		msg = "another request with this idempotency key is working on temporary draft " + draftID + " or has finished; retry to get its result"
	}
	return cerr(apierr.IdemInProgress, msg)
}

// failCommit settles a write or merge step that failed for good: the
// temporary draft is abandoned and the error stored as the request's
// result in one transaction, so a retry replays it and the draft does not
// linger. A failure that is not final (REF_MOVED, 5xx, ...) leaves the
// draft open for the retry.
//
// REV_MISMATCH and DRAFT_CLOSED mean another request with the same key
// (this one's lease ran out while it was still working) moved or closed
// the draft: that request settles it, this one answers IDEM_IN_PROGRESS
// and leaves the draft alone. IDEM_IN_PROGRESS from a step means another
// request stored the key's result first and this step's transaction rolled
// back; a draft still in flight under the finished key is a leftover of
// that race and is abandoned.
func (s *Service) failCommit(ctx context.Context, c core.Caller, req core.CommitRequest, draftID string, cause error, audited *bool) error {
	switch coreCode(cause) {
	case apierr.RevMismatch, apierr.DraftClosed:
		return errCommitBusy(draftID)
	case apierr.IdemInProgress:
		if req.Idem != nil && len(req.Idem.ScopeHash) > 0 {
			now := s.now()
			_, _ = s.pool.Exec(context.WithoutCancel(ctx), `UPDATE drafts SET state = 6, closed_at = $2, updated_at = $2, commit_scope = NULL, commit_request = NULL
			  WHERE draft_id = $1 AND kind = 2 AND state = 1 AND commit_scope = $3
			    AND EXISTS (SELECT 1 FROM idempotency_keys WHERE scope_hash = $3 AND state = 2)`, draftID, now, req.Idem.ScopeHash)
		}
		return cause
	}
	if !finalOutcome(apierr.HTTPStatus(coreCode(cause)), cause) {
		return cause
	}
	now := s.now()
	err := s.inTx(context.WithoutCancel(ctx), func(tx pgx.Tx, st *txState) error {
		tag, err := tx.Exec(ctx, `UPDATE drafts SET state = 6, closed_at = $2, updated_at = $2, commit_scope = NULL, commit_request = NULL
		  WHERE draft_id = $1 AND kind = 2 AND state = 1`, draftID, now)
		if err != nil {
			return internal(err, "abandon temporary draft")
		}
		if tag.RowsAffected() == 0 {
			return nil // already settled by another step; keep its result
		}
		if err := saveIdem(ctx, tx, req.Idem, nil, cause); err != nil {
			return err
		}
		a := auditFor(c, now, "commit", "draft/"+draftID, req.Idem)
		a.Result, a.ErrorCode = core.AuditDenied, string(coreCode(cause))
		a.Detail = map[string]any{"draft": draftID, "abandoned": true}
		if ce, ok := cause.(*core.Error); ok {
			if d, ok := ce.Details.(*core.PathForbiddenDetails); ok && d.Path != "" {
				a.Detail["path"], a.Detail["need"] = d.Path, string(d.Need)
			}
		}
		if _, err := appendAudit(ctx, tx, a); err != nil {
			return err
		}
		*audited = true
		return nil
	})
	if err != nil {
		*audited = false
	}
	if err != nil && coreCode(err) == apierr.IdemInProgress {
		return err
	}
	return cause
}

// refuseInFlight answers 423 FROZEN for a write into a temporary draft
// whose POST /commit is still in flight (D45, design 7.8): only that
// commit writes it (the write step of writeChanges with quiet set, and
// merge with a commitMode). Every draft API that changes a draft calls it
// once the caller is known to be allowed to touch the draft: changes,
// upload, scope, rebase, resolve, merge, abandon and restore, and opening
// a draft stacked on it. Once the
// draft leaves the commit (a kept conflict handed to its owner) the
// columns are cleared and these calls work again. A draft never goes back
// into flight, so a check without the row lock cannot let a write through
// that the lock would have stopped.
func refuseInFlight(d draftRow) error {
	if !d.inFlight {
		return nil
	}
	e := withDetails(cerrf(apierr.Frozen, "draft %s is the temporary draft of a POST /commit still in flight; only that commit writes it", d.id),
		map[string]any{"ref": "draft/" + d.id, "reason": "POST /commit in flight"})
	e.Next = []string{"hum draft show " + d.id}
	return e
}
