package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Draft calls beyond the core loop: GET /drafts, POST /drafts/{id}/scope
// and POST /drafts/{id}/restore.

// ListDraftsRequest holds the query of GET /drafts.
type ListDraftsRequest struct {
	Owner  string   // principal; "" = the caller's own drafts
	States []string // DraftState values; empty = non-terminal states
	Prefix string
	Kind   string // "draft" or "commit" (D45); "" = drafts plus open temporary drafts
	Cursor string
	Limit  int // 0: server default (100)
}

// DraftList is the body of GET /drafts. Drafts in a list carry no Files.
type DraftList struct {
	Drafts     []Draft `json:"drafts"`
	NextCursor *string `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

// ScopeRequest is the body of POST /drafts/{id}/scope.
type ScopeRequest struct {
	ExpectedRev int      `json:"expected_rev"`
	Add         []string `json:"add,omitempty"`
	Remove      []string `json:"remove,omitempty"`
}

// ScopeResponse is the body of POST /drafts/{id}/scope.
type ScopeResponse struct {
	DraftID       string         `json:"draft_id"`
	Rev           int            `json:"rev"`
	Paths         []string       `json:"paths"`
	ActiveChanges []ActiveChange `json:"active_changes,omitempty"`

	Raw json.RawMessage `json:"-"`
}

// ListDrafts lists drafts, newest activity first: GET /drafts.
func (c *Client) ListDrafts(ctx context.Context, r ListDraftsRequest) (*DraftList, error) {
	q := url.Values{}
	setIf(q, "owner", r.Owner)
	setIf(q, "state", strings.Join(r.States, ","))
	setIf(q, "prefix", r.Prefix)
	setIf(q, "kind", r.Kind)
	setIf(q, "cursor", r.Cursor)
	if r.Limit > 0 {
		q.Set("limit", strconv.Itoa(r.Limit))
	}
	var out DraftList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/drafts", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// SetScope adds or removes declared paths: POST /drafts/{id}/scope. It
// makes no revision but checks ExpectedRev.
func (c *Client) SetScope(ctx context.Context, draftID string, r ScopeRequest, idemKey string) (*ScopeResponse, error) {
	var out ScopeResponse
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/drafts/" + url.PathEscape(draftID) + "/scope",
		body: r, idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Restore reopens an abandoned or expired draft within 30 days of closing:
// POST /drafts/{id}/restore. The request has no body.
func (c *Client) Restore(ctx context.Context, draftID, idemKey string) (*Draft, error) {
	var out Draft
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/drafts/" + url.PathEscape(draftID) + "/restore",
		idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}
