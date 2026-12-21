package pgcore

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// core.RetentionAdmin (GET /admin/retention, POST /admin/retention:hold and
// :release; D42 Q7, Q10). Every method needs op admin (OP_FORBIDDEN) and key
// paths covering the whole repo root (PATH_FORBIDDEN), as POST /exports and
// POST /imports do (12.12); an unknown repo is NOT_FOUND, but only for a key
// that covers its root (retentionAccess checks the scope first). Times are compared
// with the service clock s.now(). Enabled comes from Config.Retention.

var _ core.RetentionAdmin = (*Service)(nil)

// maxHoldReason is RetentionHoldRequest.reason's maxLength (openapi).
const maxHoldReason = 500

// retentionAccess checks op admin, checks the key covers the repo root
// /<repo>/, then finds the repo. Order: admin, scope, repo (R5, Airing in
// #hum-dev): the scope check comes before any read of repos, so a key that
// does not cover /<repo>/ gets the same PATH_FORBIDDEN (code, message,
// details) whether or not the repo exists, and cannot probe repo names
// outside its paths. Only a key that covers the root learns NOT_FOUND.
//
// The root is built from the argument, as createRepo builds repos.prefix
// ("/" + name + "/"); a name or prefix with a malformed segment gives a
// non-canonical root, which auth.Covers never covers (PATH_FORBIDDEN, also
// without a read).
func (s *Service) retentionAccess(ctx context.Context, tx q, c core.Caller, repo, lock string) (retentionRepo, error) {
	if err := requireAdmin(c); err != nil {
		return retentionRepo{}, err
	}
	if root := retentionRoot(repo); !auth.Covers(c.Paths, root) {
		return retentionRepo{}, withDetails(cerrf(apierr.PathForbidden, "retention admin needs a key whose paths cover the whole repo %s", root),
			&core.PathForbiddenDetails{Path: root, Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops})
	}
	return lockRetentionRepo(ctx, tx, repo, lock)
}

// retentionRoot is the root /<name>/ of the repo a RetentionAdmin argument
// names: a name ("kb") or a prefix ("/kb/"), as lockRetentionRepo reads it.
func retentionRoot(repo string) string {
	return "/" + strings.Trim(repo, "/") + "/"
}

// retentionStatus reads one repo's status in tx at now.
func (s *Service) retentionStatus(ctx context.Context, tx q, r retentionRepo, now time.Time) (core.RetentionStatus, error) {
	st := core.RetentionStatus{Repo: r.prefix, Enabled: s.ret.Enabled}
	if r.hold != nil && r.hold.After(now) {
		h := r.hold.UTC()
		st.HoldUntil = &h
		st.HoldReason = strOr(r.reason)
	}
	err := tx.QueryRow(ctx, `SELECT
	    coalesce((SELECT last_seq FROM retention_progress WHERE repo_id = $1), 0),
	    (SELECT count(*) FROM retention_queue WHERE repo_id = $1 AND due_at <= $3),
	    (SELECT count(*) FROM retention_queue WHERE repo_id = $1),
	    (SELECT count(*) FROM pruned_ranges pr JOIN paths p ON p.path_id = pr.path_id WHERE pr.ref_id = $4 AND starts_with(p.path, $2)),
	    (SELECT coalesce(sum(pr.change_count), 0) FROM pruned_ranges pr JOIN paths p ON p.path_id = pr.path_id WHERE pr.ref_id = $4 AND starts_with(p.path, $2)),
	    (SELECT count(*) FROM blobs WHERE reclaim_after IS NOT NULL AND reclaimed_at IS NULL),
	    (SELECT coalesce(sum(size), 0) FROM blobs WHERE reclaim_after IS NOT NULL AND reclaimed_at IS NULL),
	    (SELECT count(*) FROM blobs WHERE reclaimed_at IS NOT NULL),
	    EXISTS (SELECT 1 FROM repos WHERE retention_hold_until > $3)`,
		r.id, r.prefix, now, mainRefID).Scan(&st.LastSeq, &st.QueueDue, &st.QueueTotal, &st.PrunedRanges, &st.PrunedChanges,
		&st.ReclaimPending, &st.ReclaimPendingBytes, &st.Reclaimed, &st.ReclaimHeld)
	if err != nil {
		return st, internal(err, "read retention status")
	}
	return st, nil
}

// RetentionStatus implements core.RetentionAdmin.
func (s *Service) RetentionStatus(ctx context.Context, c core.Caller, repo string) (core.RetentionStatus, error) {
	r, err := s.retentionAccess(ctx, s.pool, c, repo, "")
	if err != nil {
		return core.RetentionStatus{}, err
	}
	return s.retentionStatus(ctx, s.pool, r, s.now())
}

// HoldRetention implements core.RetentionAdmin. The UPDATE of the repos row
// waits for any PruneBatch of the repo (FOR SHARE on that row) and any
// ReclaimBlobs (FOR SHARE on every repos row), so when it returns no prune
// or reclaim transaction is in flight, and the next ones see the hold.
func (s *Service) HoldRetention(ctx context.Context, c core.Caller, req core.RetentionHoldRequest) (core.RetentionStatus, error) {
	out, err := s.holdRetention(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "retention.hold", "repo/"+req.Repo, req.Idem, err)
	}
	return out, err
}

func (s *Service) holdRetention(ctx context.Context, c core.Caller, req core.RetentionHoldRequest) (core.RetentionStatus, error) {
	if err := requireAdmin(c); err != nil {
		return core.RetentionStatus{}, err
	}
	now := s.now()
	until := req.Until.UTC().Truncate(time.Microsecond)
	if !until.After(now) {
		return core.RetentionStatus{}, cerrf(apierr.InvalidArgument, "until %s must be later than now (%s)", until.Format(time.RFC3339), now.Format(time.RFC3339))
	}
	// until == now + MaxHold is allowed; one microsecond later is not.
	if limit := now.Add(s.ret.MaxHold); until.After(limit) {
		return core.RetentionStatus{}, cerrf(apierr.InvalidArgument, "until %s is beyond the maximum hold of %s (HUM_RETENTION_MAX_HOLD): it must be at most %s",
			until.Format(time.RFC3339Nano), holdDuration(s.ret.MaxHold), limit.Format(time.RFC3339Nano))
	}
	if utf8.RuneCountInString(req.Reason) > maxHoldReason {
		return core.RetentionStatus{}, cerrf(apierr.InvalidArgument, "reason must be at most %d characters", maxHoldReason)
	}
	if !utf8.ValidString(req.Reason) {
		return core.RetentionStatus{}, cerr(apierr.InvalidArgument, "reason must be UTF-8")
	}
	var out core.RetentionStatus
	err := s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		r, err := s.retentionAccess(ctx, tx, c, req.Repo, "")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repos SET retention_hold_until = $2, retention_hold_reason = $3 WHERE repo_id = $1`,
			r.id, until, nullStr(req.Reason)); err != nil {
			return internal(err, "hold retention")
		}
		r.hold, r.reason = &until, nullStr(req.Reason)
		if out, err = s.retentionStatus(ctx, tx, r, now); err != nil {
			return err
		}
		if err := saveIdem(ctx, tx, req.Idem, out, nil); err != nil {
			return err
		}
		a := auditFor(c, now, "retention.hold", "repo/"+r.name, req.Idem)
		a.Detail = map[string]any{"until": until.Format(auditTimeFormat), "reason": req.Reason}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	if err != nil {
		return core.RetentionStatus{}, err
	}
	return out, nil
}

// ReleaseRetention implements core.RetentionAdmin. Releasing a repo with no
// hold changes nothing but still writes its audit entry (detail held=false).
func (s *Service) ReleaseRetention(ctx context.Context, c core.Caller, req core.RetentionReleaseRequest) (core.RetentionStatus, error) {
	out, err := s.releaseRetention(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "retention.release", "repo/"+req.Repo, req.Idem, err)
	}
	return out, err
}

func (s *Service) releaseRetention(ctx context.Context, c core.Caller, req core.RetentionReleaseRequest) (core.RetentionStatus, error) {
	if err := requireAdmin(c); err != nil {
		return core.RetentionStatus{}, err
	}
	now := s.now()
	var out core.RetentionStatus
	err := s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		r, err := s.retentionAccess(ctx, tx, c, req.Repo, "")
		if err != nil {
			return err
		}
		held := r.hold != nil && r.hold.After(now)
		if r.hold != nil || r.reason != nil {
			if _, err := tx.Exec(ctx, `UPDATE repos SET retention_hold_until = NULL, retention_hold_reason = NULL WHERE repo_id = $1`, r.id); err != nil {
				return internal(err, "release retention")
			}
		}
		r.hold, r.reason = nil, nil
		if out, err = s.retentionStatus(ctx, tx, r, now); err != nil {
			return err
		}
		if err := saveIdem(ctx, tx, req.Idem, out, nil); err != nil {
			return err
		}
		a := auditFor(c, now, "retention.release", "repo/"+r.name, req.Idem)
		a.Detail = map[string]any{"held": held}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	if err != nil {
		return core.RetentionStatus{}, err
	}
	return out, nil
}

// holdDuration writes d in whole days when it is one ("30 days"), else as
// time.Duration does ("36h0m0s").
func holdDuration(d time.Duration) string {
	const day = 24 * time.Hour
	switch {
	case d == day:
		return "1 day"
	case d > 0 && d%day == 0:
		return strconv.FormatInt(int64(d/day), 10) + " days"
	}
	return d.String()
}
