package pgcore

import (
	"context"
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
// Idempotency-Key, so a retry after a crash goes on where the first try
// stopped:
//
//   - no draft for the scope: open one;
//   - an open draft at rev 0: write the changes;
//   - an open draft at rev 1 or more: merge it.
//
// Every step that takes the draft out of "open" stores the request's final
// result in the same transaction (merged, unchanged, conflicted, abandoned).
// A draft for the scope that is no longer open therefore belongs to a
// request whose idempotency record is gone (older than IdempotencyTTL, and
// the key was used again): it is let go and the request starts over.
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
	r, err := s.commit(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "commit", "draft/-", req.Idem, err)
	}
	return r, err
}

func (s *Service) commit(ctx context.Context, c core.Caller, req core.CommitRequest) (core.CommitResult, error) {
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

	d, found, err := s.commitDraft(ctx, req.Idem)
	if err != nil {
		return res, err
	}
	if !found {
		if err := s.point(commitPointOpening); err != nil {
			return res, err
		}
		if d, err = s.openCommitDraft(ctx, c, req, scope); err != nil {
			return res, err
		}
	}
	res.DraftID = d.id
	if err := s.point(commitPointOpened); err != nil {
		return res, err
	}
	cm := &commitMode{abandon: req.OnConflict == core.CommitAbandon, message: req.Message}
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
			return res, s.failCommit(ctx, c, req, d.id, err)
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
		return res, s.failCommit(ctx, c, req, d.id, err)
	}
	res.MergeResult = m
	return res, nil
}

// commitDraft finds the temporary draft of this Idempotency-Key. A draft
// for the scope that is no longer open is let go (see Commit).
func (s *Service) commitDraft(ctx context.Context, idem *core.Idempotency) (draftRow, bool, error) {
	if idem == nil || len(idem.ScopeHash) == 0 {
		return draftRow{}, false, nil
	}
	var id string
	err := s.pool.QueryRow(ctx, `SELECT draft_id FROM drafts WHERE commit_scope = $1 AND kind = 2`, idem.ScopeHash).Scan(&id)
	if err == pgx.ErrNoRows {
		return draftRow{}, false, nil
	}
	if err != nil {
		return draftRow{}, false, internal(err, "find temporary draft")
	}
	d, err := s.loadDraft(ctx, s.pool, id, false)
	if err != nil {
		return draftRow{}, false, err
	}
	if d.state == core.DraftOpen {
		return d, true, nil
	}
	if _, err := s.pool.Exec(ctx, `UPDATE drafts SET commit_scope = NULL WHERE draft_id = $1 AND commit_scope = $2`, id, idem.ScopeHash); err != nil {
		return draftRow{}, false, internal(err, "release temporary draft")
	}
	return draftRow{}, false, nil
}

// openCommitDraft inserts the temporary draft: no draft.created, no audit
// row, no idempotent result (D45).
func (s *Service) openCommitDraft(ctx context.Context, c core.Caller, req core.CommitRequest, scope []string) (draftRow, error) {
	ticket := c.Ticket
	if ticket == "" {
		ticket = req.Ticket
	}
	var commitScope []byte
	if req.Idem != nil && len(req.Idem.ScopeHash) > 0 {
		commitScope = req.Idem.ScopeHash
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
		    agent_session, agent_runtime, agent_model, ticket, last_active_at, expires_at, created_at, updated_at, kind, commit_scope)
		  VALUES ($1, $13, $2, $3, 0, 1, $4, $5, $6, $7, $8, $9, $10, $11, $12, $11, $11, 2, $14)`,
			id, base, from, nullStr(title), c.Principal, c.KeyID, nullStr(c.AgentSession), nullStr(c.AgentRuntime),
			nullStr(c.AgentModel), nullStr(ticket), now, now.Add(core.DraftTTL), mainRefID, commitScope); err != nil {
			if isUniqueViolation(err) {
				return cerr(apierr.IdemInProgress, "another request with this idempotency key is running; retry later")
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

// failCommit settles a write or merge step that failed for good: the
// temporary draft is abandoned and the error stored as the request's
// result in one transaction, so a retry replays it and the draft does not
// linger. A failure that is not final (REF_MOVED, 5xx, ...) leaves the
// draft open for the retry.
//
// REV_MISMATCH means another request with the same key (one whose lease ran
// out while it was still working) moved the draft: that request settles
// it, this one answers IDEM_IN_PROGRESS.
func (s *Service) failCommit(ctx context.Context, c core.Caller, req core.CommitRequest, draftID string, cause error) error {
	if coreCode(cause) == apierr.RevMismatch {
		return cerr(apierr.IdemInProgress, "another request with this idempotency key is working on draft "+draftID+"; retry later")
	}
	if !finalOutcome(apierr.HTTPStatus(coreCode(cause)), cause) {
		return cause
	}
	now := s.now()
	err := s.inTx(context.WithoutCancel(ctx), func(tx pgx.Tx, st *txState) error {
		tag, err := tx.Exec(ctx, `UPDATE drafts SET state = 6, closed_at = $2, updated_at = $2 WHERE draft_id = $1 AND kind = 2 AND state = 1`, draftID, now)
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
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	if err != nil && coreCode(err) == apierr.IdemInProgress {
		return err
	}
	return cause
}
