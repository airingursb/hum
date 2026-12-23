package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
)

// Lines, keys and the audit log: GET /refs, /keys, /audit and
// POST /audit:verify.

// Ref is one line (schema Ref).
type Ref struct {
	Name         string  `json:"name"`
	Kind         string  `json:"kind"`
	HeadSeq      int64   `json:"head_seq"`
	HeadHash     string  `json:"head_hash"`
	Frozen       bool    `json:"frozen"`
	FrozenReason *string `json:"frozen_reason,omitempty"`
	CreatedAt    string  `json:"created_at,omitempty"`
}

// RefList is the body of GET /refs.
type RefList struct {
	Refs []Ref `json:"refs"`

	Raw json.RawMessage `json:"-"`
}

// IssueKeyRequest is the body of POST /keys.
type IssueKeyRequest struct {
	Name         string            `json:"name,omitempty"`
	Kind         string            `json:"kind"`
	Principal    string            `json:"principal,omitempty"`
	AuthorName   string            `json:"author_name,omitempty"`
	AuthorEmail  string            `json:"author_email,omitempty"`
	Paths        []string          `json:"paths"`
	Ops          []string          `json:"ops"`
	ExpiresIn    int64             `json:"expires_in,omitempty"`
	AgentSession string            `json:"agent_session,omitempty"`
	AgentRuntime string            `json:"agent_runtime,omitempty"`
	AgentModel   string            `json:"agent_model,omitempty"`
	Ticket       string            `json:"ticket,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	// MaxLevel is a level id (GET /levels; LevelList.Lookup turns a name
	// into one). nil = the server default, min(caller's, key_default).
	MaxLevel *int `json:"max_level,omitempty"`
}

// KeyIssued is the body of a 201 from POST /keys. Secret is shown only here.
type KeyIssued struct {
	Key    Key    `json:"key"`
	Secret string `json:"secret"`

	Raw json.RawMessage `json:"-"`
}

// ListKeysRequest holds the query of GET /keys.
type ListKeysRequest struct {
	Principal      string
	IncludeRevoked bool
	Cursor         string
	Limit          int
}

// KeyList is the body of GET /keys.
type KeyList struct {
	Keys       []Key   `json:"keys"`
	NextCursor *string `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

// AuditQuery holds the query of GET /audit.
type AuditQuery struct {
	After     int64
	Principal string
	Action    string
	Limit     int
}

// AuditEntry is one operation log record (schema AuditEntry).
type AuditEntry struct {
	ID           int64           `json:"id"`
	At           string          `json:"at"`
	Principal    string          `json:"principal"`
	KeyID        *string         `json:"key_id,omitempty"`
	OnBehalfOf   *string         `json:"on_behalf_of,omitempty"`
	AgentSession *string         `json:"agent_session,omitempty"`
	Action       string          `json:"action"`
	Target       string          `json:"target"`
	Result       string          `json:"result"`
	ErrorCode    *string         `json:"error_code,omitempty"`
	IdemKey      *string         `json:"idem_key,omitempty"`
	Detail       json.RawMessage `json:"detail,omitempty"`
	PrevHash     string          `json:"prev_hash"`
	Hash         string          `json:"hash"`
}

// AuditList is the body of GET /audit.
type AuditList struct {
	Entries   []AuditEntry `json:"entries"`
	NextAfter *int64       `json:"next_after"`

	Raw json.RawMessage `json:"-"`
}

// VerifyRequest is the body of POST /audit:verify.
type VerifyRequest struct {
	AuditOnly bool  `json:"audit_only,omitempty"`
	FromID    int64 `json:"from_id,omitempty"`
}

// VerifyLine is one line's changeset chain result.
type VerifyLine struct {
	Ref     string `json:"ref"`
	Checked int64  `json:"checked"`
	OK      bool   `json:"ok"`
}

// VerifyFailure is the first mismatch found. Chain is "audit" or a line
// name; ID is the audit id or the changeset seq. Problem is
// content_changed, chain_broken, gap or head_mismatch (13.7).
type VerifyFailure struct {
	Chain   string `json:"chain"`
	ID      int64  `json:"id"`
	At      string `json:"at,omitempty"`
	Action  string `json:"action,omitempty"`
	Problem string `json:"problem"`
}

// VerifyReport is the body of POST /audit:verify. OK is false when a
// mismatch was found; the call itself still succeeds (200).
type VerifyReport struct {
	OK           bool           `json:"ok"`
	AuditChecked int64          `json:"audit_checked"`
	Lines        []VerifyLine   `json:"lines,omitempty"`
	FirstFailure *VerifyFailure `json:"first_failure,omitempty"`

	Raw json.RawMessage `json:"-"`
}

// Refs lists the lines and their heads: GET /refs.
func (c *Client) Refs(ctx context.Context) (*RefList, error) {
	var out RefList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/refs"}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// IssueKey issues a key narrower than the caller's: POST /keys.
func (c *Client) IssueKey(ctx context.Context, r IssueKeyRequest, idemKey string) (*KeyIssued, error) {
	var out KeyIssued
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/keys", body: r,
		idemKey: c.idemKey(idemKey), want: http.StatusCreated}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ListKeys lists the keys the caller issued (all keys for admins): GET /keys.
func (c *Client) ListKeys(ctx context.Context, r ListKeysRequest) (*KeyList, error) {
	q := url.Values{}
	setIf(q, "principal", r.Principal)
	setIf(q, "cursor", r.Cursor)
	if r.IncludeRevoked {
		q.Set("include_revoked", "true")
	}
	if r.Limit > 0 {
		q.Set("limit", strconv.Itoa(r.Limit))
	}
	var out KeyList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/keys", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// GetKey reads one key, never its secret: GET /keys/{id}.
func (c *Client) GetKey(ctx context.Context, keyID string) (*Key, error) {
	var out Key
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/keys/" + url.PathEscape(keyID)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// RevokeKey revokes a key and every key it issued: DELETE /keys/{id}.
// reason may be empty.
func (c *Client) RevokeKey(ctx context.Context, keyID, reason, idemKey string) (*Key, error) {
	q := url.Values{}
	setIf(q, "reason", reason)
	var out Key
	res, err := c.do(ctx, call{method: http.MethodDelete, path: "/keys/" + url.PathEscape(keyID), query: q,
		idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ResumeKey lifts the write pause that covers a key: POST
// /keys/{id}/resume (`hum key resume`, 9.8, D47). The pause is the key's
// agent session's, so any key of that session, revoked or expired ones
// included, lifts it. A key that is not paused comes back unchanged.
// Allowed for the key's issuer chain and admins; a paused session's own
// call answers SESSION_PAUSED.
func (c *Client) ResumeKey(ctx context.Context, keyID, idemKey string) (*Key, error) {
	var out Key
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/keys/" + url.PathEscape(keyID) + "/resume",
		idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ListAudit pages through the operation log in id order: GET /audit.
func (c *Client) ListAudit(ctx context.Context, r AuditQuery) (*AuditList, error) {
	q := url.Values{}
	if r.After > 0 {
		q.Set("after", strconv.FormatInt(r.After, 10))
	}
	setIf(q, "principal", r.Principal)
	setIf(q, "action", r.Action)
	if r.Limit > 0 {
		q.Set("limit", strconv.Itoa(r.Limit))
	}
	var out AuditList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/audit", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// VerifyAudit recomputes the audit chain and, unless AuditOnly, every
// line's changeset chain: POST /audit:verify. It is a read-only POST, so it
// sends no Idempotency-Key. A broken chain is a successful call whose
// report has OK false.
func (c *Client) VerifyAudit(ctx context.Context, r VerifyRequest) (*VerifyReport, error) {
	var out VerifyReport
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/audit:verify", body: r}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}
