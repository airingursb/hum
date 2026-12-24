package client

import (
	"context"
	"net/http"
)

// CommitRequest is the body of POST /commit (design 7.8, D45). Changes
// carry inline content or copy_from; new_blob is refused (BLOB_MISSING).
type CommitRequest struct {
	Ref        string   `json:"ref,omitempty"`
	Base       string   `json:"base,omitempty"`
	Message    string   `json:"message"`
	Ticket     string   `json:"ticket,omitempty"`
	OnConflict string   `json:"on_conflict,omitempty"` // "keep_draft" (default) or "abandon"
	Changes    []Change `json:"changes"`
}

// CommitResponse is the body of POST /commit: the merge result plus the
// temporary draft's id.
type CommitResponse struct {
	MergeResponse
	DraftID string `json:"draft_id"`
}

// Commit opens a temporary draft, writes and merges it in one request:
// POST /commit. A conflict is an *Error with code MERGE_CONFLICT whose
// details say what became of the draft (draft_state).
func (c *Client) Commit(ctx context.Context, r CommitRequest, idemKey string) (*CommitResponse, error) {
	var out CommitResponse
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/commit", body: r, idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}
