package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
)

// Confidentiality levels (13.4, v0.2, D43): GET /levels, GET
// /admin/reclassifications, the level fields of PATH_FORBIDDEN and the two
// policy events. Levels are integers on the wire; GET /levels maps them to
// names.

// LevelDef is one configured level (schema LevelDef).
type LevelDef struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Conceal bool   `json:"conceal"`
}

// LevelList is the body of GET /levels.
type LevelList struct {
	Levels     []LevelDef `json:"levels"`
	Default    int        `json:"default"`
	KeyDefault int        `json:"key_default"`

	Raw json.RawMessage `json:"-"`
}

// Name is the name of level id, or its number when the deployment does not
// configure it.
func (l *LevelList) Name(id int) string {
	for _, d := range l.Levels {
		if d.ID == id {
			return d.Name
		}
	}
	return strconv.Itoa(id)
}

// Lookup turns a level name or number, as a user types it (`hum key create
// --max-level restricted`), into its id. A number must be configured too.
func (l *LevelList) Lookup(s string) (int, error) {
	for _, d := range l.Levels {
		if d.Name == s {
			return d.ID, nil
		}
	}
	if n, err := strconv.Atoi(s); err == nil {
		for _, d := range l.Levels {
			if d.ID == n {
				return n, nil
			}
		}
	}
	names := make([]string, 0, len(l.Levels))
	for _, d := range l.Levels {
		names = append(names, d.Name)
	}
	return 0, fmt.Errorf("unknown level %q (levels: %s)", s, strings.Join(names, ", "))
}

// Levels reads the deployment's level config: GET /levels.
func (c *Client) Levels(ctx context.Context) (*LevelList, error) {
	var out LevelList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/levels"}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ReclassifyQuery holds the query of GET /admin/reclassifications.
type ReclassifyQuery struct {
	Prefix string // directory ending with "/"; "" = all
	State  string // pending, running, done, superseded, failed; "" = any
	Cursor string
	Limit  int // 0: server default (100)
}

// ReclassifyJob is one backfill job after a level change (schema
// ReclassifyJob).
type ReclassifyJob struct {
	JobID      string  `json:"job_id"`
	Prefix     string  `json:"prefix"`
	From       int     `json:"from"`
	To         int     `json:"to"`
	SourceSeq  int64   `json:"source_seq"`
	State      string  `json:"state"`
	Copied     int64   `json:"copied"`
	Skipped    int64   `json:"skipped"`
	LastError  *string `json:"last_error,omitempty"`
	CreatedAt  string  `json:"created_at"`
	FinishedAt *string `json:"finished_at,omitempty"`
}

// ReclassifyList is the body of GET /admin/reclassifications.
type ReclassifyList struct {
	Jobs       []ReclassifyJob `json:"jobs"`
	NextCursor *string         `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

// ListReclassifications lists backfill jobs, newest first: GET
// /admin/reclassifications (admin). Jobs on prefixes the key cannot read
// are not listed.
func (c *Client) ListReclassifications(ctx context.Context, r ReclassifyQuery) (*ReclassifyList, error) {
	q := url.Values{}
	setIf(q, "prefix", r.Prefix)
	setIf(q, "state", r.State)
	setIf(q, "cursor", r.Cursor)
	if r.Limit > 0 {
		q.Set("limit", strconv.Itoa(r.Limit))
	}
	var out ReclassifyList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/admin/reclassifications", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// PathForbiddenDetails is the details object of PATH_FORBIDDEN, OP_FORBIDDEN
// and MERGE_NOT_ALLOWED. NeedLevel and PathLevel are set only when a level
// without conceal was the reason (v0.2); when issuing a key, only NeedLevel
// (the max_level asked for).
type PathForbiddenDetails struct {
	Path      string   `json:"path,omitempty"`
	Need      string   `json:"need,omitempty"`
	KeyID     string   `json:"key_id,omitempty"`
	KeyPaths  []string `json:"key_paths,omitempty"`
	KeyOps    []string `json:"key_ops,omitempty"`
	NeedLevel *int     `json:"need_level,omitempty"`
	PathLevel *int     `json:"path_level,omitempty"`
}

// Forbidden decodes the details of a PATH_FORBIDDEN, OP_FORBIDDEN or
// MERGE_NOT_ALLOWED error; ok is false for other codes or unreadable
// details.
func (e *Error) Forbidden() (d PathForbiddenDetails, ok bool) {
	switch e.Code {
	case apierr.PathForbidden, apierr.OpForbidden, apierr.MergeNotAllowed:
	default:
		return d, false
	}
	if len(e.Details) == 0 {
		return d, true
	}
	if err := json.Unmarshal(e.Details, &d); err != nil {
		return PathForbiddenDetails{}, false
	}
	return d, true
}

// Event types (schema EventType).
const (
	EventChangesetMerged   = "changeset.merged"
	EventDraftConflict     = "draft.conflict"
	EventDraftCreated      = "draft.created"
	EventDraftRevised      = "draft.revised"
	EventDraftStateChanged = "draft.state_changed"
	EventPolicyChanged     = "policy.changed"  // v0.2
	EventReclassifyDone    = "reclassify.done" // v0.2
)

// PolicyChangedData is the data of a policy.changed event: a merge changed
// the compiled policy of a repo. ChangedPrefixes lists only prefixes the
// receiving key can read.
type PolicyChangedData struct {
	Repo            string   `json:"repo"`
	SourceSeq       int64    `json:"source_seq"`
	ChangedPrefixes []string `json:"changed_prefixes"`
}

// ReclassifyDoneData is the data of a reclassify.done event: the backfill
// of Prefix to level To finished.
type ReclassifyDoneData struct {
	JobID  string `json:"job_id"`
	Prefix string `json:"prefix"`
	To     int    `json:"to"`
}

// PolicyChanged decodes the data of a policy.changed event.
func (e Event) PolicyChanged() (PolicyChangedData, error) {
	var d PolicyChangedData
	if e.Type != EventPolicyChanged {
		return d, fmt.Errorf("event %d is %s, not %s", e.ID, e.Type, EventPolicyChanged)
	}
	return d, json.Unmarshal(e.Data, &d)
}

// ReclassifyDone decodes the data of a reclassify.done event.
func (e Event) ReclassifyDone() (ReclassifyDoneData, error) {
	var d ReclassifyDoneData
	if e.Type != EventReclassifyDone {
		return d, fmt.Errorf("event %d is %s, not %s", e.ID, e.Type, EventReclassifyDone)
	}
	return d, json.Unmarshal(e.Data, &d)
}
