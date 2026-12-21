package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/airingursb/hum/internal/apierr"
)

// Retention prune job (6.13, D42): GET /admin/retention, POST
// /admin/retention:hold and :release, the retention.pruned event and the
// VERSION_PRUNED details.

// RetentionStatus is the prune job state of one repo (schema
// RetentionStatus). The queue and pruned counts are the repo's;
// ReclaimPending, ReclaimPendingBytes and Reclaimed are for all repos
// together. HoldUntil and HoldReason are nil when the repo is not on hold.
type RetentionStatus struct {
	Repo                string  `json:"repo"`
	Enabled             bool    `json:"enabled"`
	HoldUntil           *string `json:"hold_until,omitempty"`
	HoldReason          *string `json:"hold_reason,omitempty"`
	ReclaimHeld         bool    `json:"reclaim_held"`
	LastSeq             int64   `json:"last_seq"`
	QueueDue            int64   `json:"queue_due"`
	QueueTotal          int64   `json:"queue_total"`
	PrunedRanges        int64   `json:"pruned_ranges"`
	PrunedChanges       int64   `json:"pruned_changes"`
	ReclaimPending      int64   `json:"reclaim_pending"`
	ReclaimPendingBytes int64   `json:"reclaim_pending_bytes"`
	Reclaimed           int64   `json:"reclaimed"`

	Raw json.RawMessage `json:"-"`
}

// RetentionHoldRequest is the body of POST /admin/retention:hold. Until is
// an RFC 3339 date-time later than now and at most HUM_RETENTION_MAX_HOLD
// (default 30 days) ahead; Reason is at most 500 characters.
type RetentionHoldRequest struct {
	Repo   string `json:"repo"`
	Until  string `json:"until"`
	Reason string `json:"reason,omitempty"`
}

// RetentionReleaseRequest is the body of POST /admin/retention:release.
type RetentionReleaseRequest struct {
	Repo string `json:"repo"`
}

// RetentionStatus reads the prune job state of repo (a name like "kb"):
// GET /admin/retention (admin; the key's paths must cover /<repo>/).
func (c *Client) RetentionStatus(ctx context.Context, repo string) (*RetentionStatus, error) {
	var out RetentionStatus
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/admin/retention", query: url.Values{"repo": {repo}}}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// HoldRetention stops pruning the repo until r.Until; while any repo is on
// hold no content is deleted for any repo: POST /admin/retention:hold.
func (c *Client) HoldRetention(ctx context.Context, r RetentionHoldRequest, idemKey string) (*RetentionStatus, error) {
	var out RetentionStatus
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/admin/retention:hold", body: r,
		idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ReleaseRetention ends the repo's hold; releasing a repo with no hold
// succeeds: POST /admin/retention:release.
func (c *Client) ReleaseRetention(ctx context.Context, r RetentionReleaseRequest, idemKey string) (*RetentionStatus, error) {
	var out RetentionStatus
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/admin/retention:release", body: r,
		idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// PrunedRange is a run of versions the prune job removed (schema
// PrunedRange): From and To are versions like "main@1003", To exclusive.
type PrunedRange struct {
	From    string  `json:"from"`
	To      string  `json:"to"`
	Changes int     `json:"changes"`
	FirstAt *string `json:"first_at,omitempty"`
	LastAt  *string `json:"last_at,omitempty"`
}

// PrunedRange decodes the range of a history entry of kind "pruned"; nil
// for other entries.
func (e *HistoryEntry) PrunedRange() (*PrunedRange, error) {
	if e.Kind != "pruned" || len(e.Pruned) == 0 || string(e.Pruned) == "null" {
		return nil, nil
	}
	var p PrunedRange
	if err := json.Unmarshal(e.Pruned, &p); err != nil {
		return nil, fmt.Errorf("client: bad pruned range in history: %w", err)
	}
	return &p, nil
}

// RetentionRuleRef names the rule that allowed a prune (schema
// RetentionRuleRef).
type RetentionRuleRef struct {
	Repo         string `json:"repo"`
	Pattern      string `json:"pattern"`
	KeepVersions *int   `json:"keep_versions,omitempty"`
	KeepDays     *int   `json:"keep_days,omitempty"`
}

// VersionPrunedDetails is the details object of VERSION_PRUNED (schema
// VersionPrunedDetails). Path and Version are always set. Reads on main
// also carry Pruned, OldestKept and Rule; content of a closed draft's
// revision has no pruned range, and they are then empty (D42).
type VersionPrunedDetails struct {
	Path       string            `json:"path"`
	Version    string            `json:"version"`
	Pruned     *PrunedRange      `json:"pruned,omitempty"`
	OldestKept string            `json:"oldest_kept,omitempty"`
	Rule       *RetentionRuleRef `json:"rule,omitempty"`
}

// VersionPruned decodes the details of a VERSION_PRUNED error; ok is false
// for any other error.
func VersionPruned(err error) (d *VersionPrunedDetails, ok bool) {
	e, isAPI := AsError(err)
	if !isAPI || e.Code != apierr.VersionPruned {
		return nil, false
	}
	d = &VersionPrunedDetails{}
	if len(e.Details) > 0 {
		_ = json.Unmarshal(e.Details, d)
	}
	return d, true
}

// RetentionPrunedData is the data of a retention.pruned event (schema
// RetentionPrunedData): one prune batch of one repo. The counts and the seq
// range are the whole batch's; Files leaves out paths the key cannot read.
type RetentionPrunedData struct {
	Repo           string   `json:"repo"`
	RuleSetSeq     int64    `json:"rule_set_seq"`
	PathCount      int      `json:"path_count"`
	VersionCount   int      `json:"version_count"`
	Bytes          int64    `json:"bytes"`
	FromSeq        int64    `json:"from_seq"`
	ToSeq          int64    `json:"to_seq"`
	Files          []string `json:"files"`
	FilesTruncated bool     `json:"files_truncated"`
}

// EventRetentionPruned is the type of the event the prune job sends.
const EventRetentionPruned = "retention.pruned"

// RetentionPruned decodes the data of a retention.pruned event; it is an
// error to call it on another type.
func (e *Event) RetentionPruned() (*RetentionPrunedData, error) {
	if e.Type != EventRetentionPruned {
		return nil, fmt.Errorf("client: event %d is %s, not %s", e.ID, e.Type, EventRetentionPruned)
	}
	var d RetentionPrunedData
	if err := json.Unmarshal(e.Data, &d); err != nil {
		return nil, fmt.Errorf("client: bad %s data: %w", EventRetentionPruned, err)
	}
	return &d, nil
}
