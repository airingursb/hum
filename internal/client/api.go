package client

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The methods below are one per endpoint. Write methods take an
// idempotency key; "" makes a fresh one, which every retry of that call
// then reuses (9.6).

// ReadFile reads one file: GET /files.
func (c *Client) ReadFile(ctx context.Context, r ReadFileRequest) (*FileResponse, error) {
	q := url.Values{"path": {r.Path}}
	setIf(q, "ref", r.Ref)
	setIf(q, "lines", r.Lines)
	if r.Hints != nil {
		q.Set("hints", strconv.FormatBool(*r.Hints))
	}
	var out FileResponse
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/files", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// BatchGetFiles reads many files: POST /files:batchGet. It is a read-only
// POST, so it sends no Idempotency-Key.
func (c *Client) BatchGetFiles(ctx context.Context, r BatchGetRequest) (*BatchGetResponse, error) {
	var out BatchGetResponse
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/files:batchGet", body: r}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Tree lists a directory: GET /tree.
func (c *Client) Tree(ctx context.Context, r TreeRequest) (*TreeResponse, error) {
	q := url.Values{"path": {r.Path}}
	setIf(q, "ref", r.Ref)
	setIf(q, "cursor", r.Cursor)
	if r.Depth > 0 {
		q.Set("depth", strconv.Itoa(r.Depth))
	}
	if r.Limit > 0 {
		q.Set("limit", strconv.Itoa(r.Limit))
	}
	var out TreeResponse
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/tree", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// OpenDraft opens a draft: POST /drafts.
func (c *Client) OpenDraft(ctx context.Context, r OpenDraftRequest, idemKey string) (*DraftOpened, error) {
	var out DraftOpened
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/drafts", body: r,
		idemKey: c.idemKey(idemKey), want: http.StatusCreated}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// GetDraft reads a draft: GET /drafts/{id}.
func (c *Client) GetDraft(ctx context.Context, draftID string) (*Draft, error) {
	var out Draft
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/drafts/" + url.PathEscape(draftID)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// WriteChanges writes a batch of changes as one revision: POST /drafts/{id}/changes.
func (c *Client) WriteChanges(ctx context.Context, draftID string, r ChangesRequest, idemKey string) (*RevisionResult, error) {
	var out RevisionResult
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/drafts/" + url.PathEscape(draftID) + "/changes",
		body: r, idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Merge merges a draft at revision rev: POST /drafts/{id}/merge.
func (c *Client) Merge(ctx context.Context, draftID string, rev int, idemKey string) (*MergeResponse, error) {
	var out MergeResponse
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/drafts/" + url.PathEscape(draftID) + "/merge",
		body: MergeRequest{Rev: rev}, idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Abandon abandons a draft: POST /drafts/{id}/abandon. reason may be empty.
func (c *Client) Abandon(ctx context.Context, draftID, reason, idemKey string) (*Draft, error) {
	var out Draft
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/drafts/" + url.PathEscape(draftID) + "/abandon",
		body: ReasonRequest{Reason: reason}, idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Whoami describes the calling key: GET /whoami.
func (c *Client) Whoami(ctx context.Context) (*Key, error) {
	var out Key
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/whoami"}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// InlineContent encodes data for Change.ContentB64.
func InlineContent(data []byte) *string {
	s := base64.StdEncoding.EncodeToString(data)
	return &s
}

// InlineContentLimit is the largest content a Change may carry inline
// (openapi Change: content_b64 <= 1 MB decoded; core.InlineContentLimit).
const InlineContentLimit = 1 << 20

func setIf(q url.Values, k, v string) {
	if v != "" {
		q.Set(k, v)
	}
}

// History lists the change history of a file, newest first: GET /history.
func (c *Client) History(ctx context.Context, r HistoryRequest) (*HistoryResponse, error) {
	q := url.Values{"path": {r.Path}}
	setIf(q, "ref", r.Ref)
	setIf(q, "cursor", r.Cursor)
	if r.Expand {
		q.Set("expand", "true")
	}
	if r.Limit > 0 {
		q.Set("limit", strconv.Itoa(r.Limit))
	}
	var out HistoryResponse
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/history", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Diff compares two versions under a prefix: GET /diff.
func (c *Client) Diff(ctx context.Context, r DiffRequest) (*DiffResponse, error) {
	q := url.Values{"from": {r.From}, "to": {r.To}, "prefix": {r.Prefix}}
	setIf(q, "format", r.Format)
	var out DiffResponse
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/diff", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Changeset reads one changeset of a line: GET /changesets/{seq}. ref is
// the line name; "" means the server default (main).
func (c *Client) Changeset(ctx context.Context, seq int64, ref string) (*Changeset, error) {
	q := url.Values{}
	setIf(q, "ref", ref)
	var out Changeset
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/changesets/" + strconv.FormatInt(seq, 10), query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ActiveChanges lists live drafts that also touch paths: GET /active-changes.
// excludeDraft may be empty.
func (c *Client) ActiveChanges(ctx context.Context, paths []string, excludeDraft string) (*ActiveChangesResponse, error) {
	q := url.Values{"paths": {strings.Join(paths, ",")}}
	setIf(q, "exclude_draft", excludeDraft)
	var out ActiveChangesResponse
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/active-changes", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// DraftDiff shows what a draft revision changed: GET /drafts/{id}/diff.
func (c *Client) DraftDiff(ctx context.Context, draftID string, r DraftDiffRequest) (*DiffResponse, error) {
	q := url.Values{}
	if r.Rev > 0 {
		q.Set("rev", strconv.Itoa(r.Rev))
	}
	setIf(q, "against", r.Against)
	setIf(q, "format", r.Format)
	var out DiffResponse
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/drafts/" + url.PathEscape(draftID) + "/diff", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// DraftConflicts lists a draft's unresolved conflicts: GET /drafts/{id}/conflicts.
func (c *Client) DraftConflicts(ctx context.Context, draftID string) (*ConflictDetails, error) {
	var out ConflictDetails
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/drafts/" + url.PathEscape(draftID) + "/conflicts"}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Rebase moves a draft's base to a newer version: POST /drafts/{id}/rebase.
// Conflicts come back as a MERGE_CONFLICT *Error; the new revision is
// committed all the same.
func (c *Client) Rebase(ctx context.Context, draftID string, r RebaseRequest, idemKey string) (*RevisionResult, error) {
	var out RevisionResult
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/drafts/" + url.PathEscape(draftID) + "/rebase",
		body: r, idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Resolve settles conflicts as one new revision: POST /drafts/{id}/resolve.
func (c *Client) Resolve(ctx context.Context, draftID string, r ResolveRequest, idemKey string) (*RevisionResult, error) {
	var out RevisionResult
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/drafts/" + url.PathEscape(draftID) + "/resolve",
		body: r, idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}
