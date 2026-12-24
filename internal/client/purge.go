package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// Hard delete of content (13.9): POST /admin/purge:preview and POST
// /admin/purge, the blob.purged event and the PURGED details.

// PurgeTarget names the content to purge: Blob ("sha256:<hex>"), or Path
// at Ref (default main). Exactly one of Blob and Path.
type PurgeTarget struct {
	Blob string `json:"blob,omitempty"`
	Path string `json:"path,omitempty"`
	Ref  string `json:"ref,omitempty"`
}

// PurgeRequest is the body of POST /admin/purge.
type PurgeRequest struct {
	PurgeTarget
	Reason string `json:"reason"`
}

// PurgeRecord is the record of a purge (schema PurgeRecord). Record is the
// audit entry number reads report with 410 PURGED.
type PurgeRecord struct {
	Record    int64   `json:"record"`
	Blob      string  `json:"blob"`
	Size      int64   `json:"size"`
	GitSHA1   string  `json:"git_sha1"`
	PurgedAt  string  `json:"purged_at"`
	Principal string  `json:"principal"`
	KeyID     *string `json:"key_id"`
	Reason    string  `json:"reason"`
	Done      bool    `json:"done"`
	DoneAt    *string `json:"done_at"`
}

// PurgeVersion is one interval of a line whose file holds the content;
// ToSeq nil = still the head.
type PurgeVersion struct {
	Ref     string `json:"ref"`
	Path    string `json:"path"`
	FromSeq int64  `json:"from_seq"`
	ToSeq   *int64 `json:"to_seq"`
}

// PurgeDraftRef is one place a draft names the content.
type PurgeDraftRef struct {
	DraftID string  `json:"draft_id"`
	State   string  `json:"state"`
	Path    *string `json:"path"`
	Rev     int     `json:"rev"`
	Where   string  `json:"where"`
}

// PurgeGitCommit is a git commit whose tree holds the content.
type PurgeGitCommit struct {
	Repo     string `json:"repo"`
	GitSHA   string `json:"git_sha"`
	Ref      string `json:"ref"`
	Seq      int64  `json:"seq"`
	Relation string `json:"relation"`
}

// PurgePlan is the reply of POST /admin/purge:preview (schema PurgePlan).
type PurgePlan struct {
	Blob       string           `json:"blob"`
	Size       int64            `json:"size"`
	GitSHA1    string           `json:"git_sha1"`
	IsText     bool             `json:"is_text"`
	Levels     []int            `json:"levels"`
	Purged     *PurgeRecord     `json:"purged"`
	Blocked    []string         `json:"blocked"`
	Versions   []PurgeVersion   `json:"versions"`
	Drafts     []PurgeDraftRef  `json:"drafts"`
	GitCommits []PurgeGitCommit `json:"git_commits"`
	Uploads    int              `json:"uploads"`
	Bundles    []string         `json:"bundles"`
	Truncated  bool             `json:"truncated"`

	Raw json.RawMessage `json:"-"`
}

// PurgeDeleted is what one purge call deleted.
type PurgeDeleted struct {
	Objects  int      `json:"objects"`
	Versions int      `json:"versions"`
	Bundles  []string `json:"bundles"`
}

// PurgeResult is the reply of POST /admin/purge (schema PurgeResult).
type PurgeResult struct {
	PurgeRecord
	Already bool         `json:"already"`
	Plan    PurgePlan    `json:"plan"`
	Deleted PurgeDeleted `json:"deleted"`

	Raw json.RawMessage `json:"-"`
}

// PreviewPurge lists what a purge of t would remove; it changes nothing.
// Admin, with a key whose paths cover /.
func (c *Client) PreviewPurge(ctx context.Context, t PurgeTarget) (*PurgePlan, error) {
	var out PurgePlan
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/admin/purge:preview", body: t}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Purge hard-deletes the content: POST /admin/purge. Sending it again
// (same or new idempotency key) finishes a purge a crash left unfinished.
func (c *Client) Purge(ctx context.Context, r PurgeRequest, idemKey string) (*PurgeResult, error) {
	var out PurgeResult
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/admin/purge", body: r, idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// EventBlobPurged is the type of the event a purge sends.
const EventBlobPurged = "blob.purged"

// BlobPurgedData is the data of a blob.purged event: drop this content
// from local caches.
type BlobPurgedData struct {
	Blob           string   `json:"blob"`
	Record         int64    `json:"record"`
	PurgedAt       string   `json:"purged_at"`
	Paths          []string `json:"paths"`
	PathsTruncated bool     `json:"paths_truncated"`
}

// BlobPurged decodes the data of a blob.purged event; it is an error to
// call it on another type.
func (e *Event) BlobPurged() (*BlobPurgedData, error) {
	if e.Type != EventBlobPurged {
		return nil, fmt.Errorf("client: event %d is %s, not %s", e.ID, e.Type, EventBlobPurged)
	}
	var d BlobPurgedData
	if err := json.Unmarshal(e.Data, &d); err != nil {
		return nil, fmt.Errorf("client: bad %s data: %w", EventBlobPurged, err)
	}
	return &d, nil
}
