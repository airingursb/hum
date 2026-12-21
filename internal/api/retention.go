package api

import (
	"context"
	"time"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/core"
)

// Retention admin (6.13, D42): GET /admin/retention, POST
// /admin/retention:hold and POST /admin/retention:release (`hum retention
// status|hold|release`). The HTTP layer checks x-hum-ops (admin) and the
// request's shape. The rest is core's (core.RetentionAdmin): whether the
// key's paths cover /<repo>/ (PATH_FORBIDDEN), whether the repo exists
// (NOT_FOUND), and whether until is later than now and at most
// HUM_RETENTION_MAX_HOLD ahead (INVALID_ARGUMENT). Those depend on the
// service clock and deployment config, and a 400 here consumes no
// Idempotency-Key, so a retry of a hold that already succeeded must not be
// refused here just because time moved on.

// MaxRetentionHoldReason caps RetentionHoldRequest.reason (openapi
// maxLength 500, in characters).
const MaxRetentionHoldReason = 500

// retentionAdminOf returns c's retention admin surface, or nil.
//
// D42 has api.Core embed core.RetentionAdmin in R7. pgcore implements it in
// R5; until then humd's core does not have the three methods, and embedding
// the interface would stop cmd/humd from building. So the server takes it
// from Core when Core has it, and otherwise answers the three routes 503
// UNAVAILABLE (featureOff), like any feature it was built without.
//
// TODO(R5): once R5 is merged and pgcore implements core.RetentionAdmin,
// make api.Core embed core.RetentionAdmin and delete this function, the
// Server.retention field (and its nil checks in the three handlers), and
// TestRetentionAdminOff.
func retentionAdminOf(c Core) core.RetentionAdmin {
	ra, _ := c.(core.RetentionAdmin)
	return ra
}

func retentionOff() error { return featureOff("retention admin") }

func (rc *reqCtx) getRetentionStatus() (int, any, error) {
	if rc.s.retention == nil {
		return 0, nil, retentionOff()
	}
	repo, err := required(rc.r.URL.Query(), "repo")
	if err != nil {
		return 0, nil, err
	}
	if err := validRepoName("repo", repo); err != nil {
		return 0, nil, err
	}
	st, err := rc.s.retention.RetentionStatus(rc.r.Context(), rc.caller, repo)
	if err != nil {
		return 0, nil, err
	}
	return 200, toRetentionStatus(repo, st), nil
}

type retentionHoldReq struct {
	Repo   *string `json:"repo"`
	Until  *string `json:"until"`
	Reason string  `json:"reason"`
}

type retentionReleaseReq struct {
	Repo *string `json:"repo"`
}

func (rc *reqCtx) holdRetention() (writeOp, error) {
	if rc.s.retention == nil {
		return writeOp{}, retentionOff()
	}
	var req retentionHoldReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Repo == nil {
		return writeOp{}, badArg("repo is required")
	}
	if err := validRepoName("repo", *req.Repo); err != nil {
		return writeOp{}, err
	}
	if req.Until == nil || *req.Until == "" {
		return writeOp{}, badArg("until is required")
	}
	until, err := time.Parse(time.RFC3339, *req.Until)
	if err != nil {
		return writeOp{}, badArg("until must be an RFC 3339 date-time, like 2027-01-02T00:00:00Z")
	}
	if utf8.RuneCountInString(req.Reason) > MaxRetentionHoldReason {
		return writeOp{}, badArg("reason is longer than 500 characters")
	}
	repo := *req.Repo
	in := core.RetentionHoldRequest{Repo: repo, Until: until, Reason: req.Reason}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.retention.HoldRetention(ctx, rc.caller, in)
		},
		wire: wireAs(func(st core.RetentionStatus) any { return toRetentionStatus(repo, st) }),
	}, nil
}

func (rc *reqCtx) releaseRetention() (writeOp, error) {
	if rc.s.retention == nil {
		return writeOp{}, retentionOff()
	}
	var req retentionReleaseReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Repo == nil {
		return writeOp{}, badArg("repo is required")
	}
	if err := validRepoName("repo", *req.Repo); err != nil {
		return writeOp{}, err
	}
	repo := *req.Repo
	in := core.RetentionReleaseRequest{Repo: repo}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.retention.ReleaseRetention(ctx, rc.caller, in)
		},
		wire: wireAs(func(st core.RetentionStatus) any { return toRetentionStatus(repo, st) }),
	}, nil
}

// wireRetentionStatus is openapi RetentionStatus. hold_until and
// hold_reason are always sent, null when the repo is not on hold.
type wireRetentionStatus struct {
	Repo                string  `json:"repo"`
	Enabled             bool    `json:"enabled"`
	HoldUntil           *string `json:"hold_until"`
	HoldReason          *string `json:"hold_reason"`
	ReclaimHeld         bool    `json:"reclaim_held"`
	LastSeq             int64   `json:"last_seq"`
	QueueDue            int64   `json:"queue_due"`
	QueueTotal          int64   `json:"queue_total"`
	PrunedRanges        int64   `json:"pruned_ranges"`
	PrunedChanges       int64   `json:"pruned_changes"`
	ReclaimPending      int64   `json:"reclaim_pending"`
	ReclaimPendingBytes int64   `json:"reclaim_pending_bytes"`
	Reclaimed           int64   `json:"reclaimed"`
}

// toRetentionStatus renders core's status of repo (a name, as requested).
// A reason left over from a hold that has ended is not sent: hold_reason
// explains hold_until and is null with it.
func toRetentionStatus(repo string, st core.RetentionStatus) wireRetentionStatus {
	prefix := st.Repo
	if prefix == "" {
		prefix = "/" + repo + "/"
	}
	w := wireRetentionStatus{
		Repo:                prefix,
		Enabled:             st.Enabled,
		HoldUntil:           timePtr(st.HoldUntil),
		ReclaimHeld:         st.ReclaimHeld,
		LastSeq:             st.LastSeq,
		QueueDue:            st.QueueDue,
		QueueTotal:          st.QueueTotal,
		PrunedRanges:        st.PrunedRanges,
		PrunedChanges:       st.PrunedChanges,
		ReclaimPending:      st.ReclaimPending,
		ReclaimPendingBytes: st.ReclaimPendingBytes,
		Reclaimed:           st.Reclaimed,
	}
	if w.HoldUntil != nil {
		w.HoldReason = strPtr(st.HoldReason)
	}
	return w
}
