package pgcore

import (
	"context"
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
	d, err := s.commitDraft(ctx, c, req, scope)
	if err != nil {
		return res, err
	}
	res.DraftID = d.id
	if err := cr.point(commitPointOpened); err != nil {
		return res, err
	}
	switch d.state {
	case core.DraftOpen:
	case core.DraftMerged:
		// An earlier attempt merged but its reply was lost with the
		// idempotency record (only possible once the record expired).
		return s.commitDone(ctx, d)
	case core.DraftConflicted:
		det, err := s.loadConflicts(ctx, s.pool, d)
		if err != nil {
			return res, err
		}
		det.DraftState = d.state
		e := withDetails(cerrf(apierr.MergeConflict, "%d file(s) conflict with %s", len(det.Conflicts), det.Against), det)
		e.Next = []string{"hum conflicts " + d.id, "hum sync " + d.id}
		return res, e
	default:
		return res, closedErr(d)
	}

	// 2 write, unless an earlier attempt did
	if d.rev == 0 {
		if _, err := s.writeChanges(ctx, c, core.WriteChangesRequest{DraftID: d.id, ExpectedRev: 0, Message: req.Message,
			Changes: req.Changes, Idem: req.Idem}, true); err != nil {
			return res, s.dropCommitDraft(ctx, d.id, err)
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
		return res, s.dropCommitDraft(ctx, d.id, err)
	}
	res.MergeResult = m
	return res, nil
}

// commitDraft returns the temporary draft of this request: the one an
// earlier attempt with the same idempotency scope opened, or a new one. A
// new draft sends no draft.created and writes no audit row (#84).
func (s *Service) commitDraft(ctx context.Context, c core.Caller, req core.CommitRequest, scope []string) (draftRow, error) {
	var key []byte
	if req.Idem != nil && len(req.Idem.ScopeHash) > 0 {
		key = req.Idem.ScopeHash
		if d, ok, err := s.findCommitDraft(ctx, key); err != nil || ok {
			return d, err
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
		    agent_session, agent_runtime, agent_model, ticket, last_active_at, expires_at, created_at, updated_at, kind, commit_scope)
		  VALUES ($1, $2, $3, $4, 0, 1, $5, $6, $7, $8, $9, $10, $11, $12, $13, $12, $12, 2, $14)`,
			id, mainRefID, base, from, req.Message, c.Principal, c.KeyID, nullStr(c.AgentSession), nullStr(c.AgentRuntime),
			nullStr(c.AgentModel), nullStr(ticket), now, now.Add(core.DraftTTL), key); err != nil {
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
		// Another attempt with the same scope got there first.
		d, ok, ferr := s.findCommitDraft(ctx, key)
		if ferr == nil && !ok {
			ferr = internal(err, "find temporary draft")
		}
		return d, ferr
	}
	if err != nil {
		return draftRow{}, internal(err, "insert temporary draft")
	}
	return s.loadDraft(ctx, s.pool, id, false)
}

func (s *Service) findCommitDraft(ctx context.Context, key []byte) (draftRow, bool, error) {
	d, err := scanDraft(s.pool.QueryRow(ctx, `SELECT `+draftColumns+` FROM drafts d WHERE d.commit_scope = $1 AND d.kind = 2`, key))
	if isNoRows(err) {
		return d, false, nil
	}
	if err != nil {
		return d, false, internal(err, "find temporary draft")
	}
	return d, true, nil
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

// dropCommitDraft abandons the temporary draft when the commit failed for
// good (the error would be stored as the idempotent reply), so it does not
// sit open for 14 days. Retryable failures (REF_MOVED, 5xx, ...) keep it for
// the retry. The draft was never announced, so no event is sent. Returns
// cause.
func (s *Service) dropCommitDraft(ctx context.Context, id string, cause error) error {
	code := coreCode(cause)
	if !finalOutcome(apierr.HTTPStatus(code), cause) {
		return cause
	}
	now := s.now()
	_, _ = s.pool.Exec(context.WithoutCancel(ctx), `UPDATE drafts SET state = 6, closed_at = $2, updated_at = $2
	  WHERE draft_id = $1 AND kind = 2 AND state IN (1, 4)`, id, now)
	return cause
}

// commitDone rebuilds the reply of a temporary draft that is already merged.
func (s *Service) commitDone(ctx context.Context, d draftRow) (core.CommitResult, error) {
	res := core.CommitResult{DraftID: d.id, MergeResult: core.MergeResult{Ref: "main", Seq: d.mergedSeq, Unchanged: d.unchanged,
		AutoMerged: []core.AutoMergedFile{}, Dropped: []string{}, Attempts: 1}}
	if !d.unchanged {
		var hb []byte
		if err := s.pool.QueryRow(ctx, `SELECT hash FROM changesets WHERE ref_id = 1 AND seq = $1`, d.mergedSeq).Scan(&hb); err != nil {
			return res, internal(err, "read changeset")
		}
		res.ChangesetHash = mustHash(hb)
	}
	return res, nil
}
