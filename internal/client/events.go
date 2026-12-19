package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Events, webhooks and git bridge jobs: GET /events, POST, GET and DELETE
// /webhooks, POST /imports and /exports and GET /imports/{id} and
// /exports/{id}.

// EventQuery holds the query of GET /events.
type EventQuery struct {
	After  int64
	Types  []string // EventType values; empty = all
	Prefix string
	Wait   int // seconds to long-poll, 0..60
	Limit  int // 0: server default (100)
}

// Event is one event (15.3); Actor and Data are kept as sent.
type Event struct {
	ID     int64           `json:"id"`
	Type   string          `json:"type"`
	Schema int             `json:"schema"`
	At     string          `json:"at"`
	Actor  json.RawMessage `json:"actor"`
	Data   json.RawMessage `json:"data"`
}

// EventList is the body of GET /events. Pass NextAfter as After next time.
type EventList struct {
	Events    []Event `json:"events"`
	NextAfter int64   `json:"next_after"`

	Raw json.RawMessage `json:"-"`
}

// CreateWebhookRequest is the body of POST /webhooks.
type CreateWebhookRequest struct {
	URL      string   `json:"url"`
	Types    []string `json:"types,omitempty"`
	Prefixes []string `json:"prefixes,omitempty"`
}

// Webhook is a push URL and its delivery state, never its secret.
type Webhook struct {
	HookID        string   `json:"hook_id"`
	URL           string   `json:"url"`
	Types         []string `json:"types"`
	Prefixes      []string `json:"prefixes"`
	KeyID         string   `json:"key_id,omitempty"`
	Owner         string   `json:"owner,omitempty"`
	State         string   `json:"state"`
	Cursor        int64    `json:"cursor"`
	Attempts      int      `json:"attempts"`
	NextAttemptAt *string  `json:"next_attempt_at,omitempty"`
	LastStatus    *int     `json:"last_status,omitempty"`
	LastError     *string  `json:"last_error,omitempty"`
	CreatedAt     string   `json:"created_at"`
}

// WebhookCreated is the body of a 201 from POST /webhooks. Secret is shown
// only here.
type WebhookCreated struct {
	Webhook Webhook `json:"webhook"`
	Secret  string  `json:"secret"`

	Raw json.RawMessage `json:"-"`
}

// WebhookList is the body of GET /webhooks.
type WebhookList struct {
	Webhooks []Webhook `json:"webhooks"`

	Raw json.RawMessage `json:"-"`
}

// StartImportRequest is the body of POST /imports.
type StartImportRequest struct {
	Repo      string `json:"repo"`
	RemoteURL string `json:"remote_url"`
	Branch    string `json:"branch,omitempty"`
}

// StartExportRequest is the body of POST /exports. Push nil means the
// server default (true).
type StartExportRequest struct {
	Repo   string `json:"repo"`
	Push   *bool  `json:"push,omitempty"`
	Remote string `json:"remote,omitempty"`
}

// Job is a git import or export job (schema Job). Error is the 9.7 error
// object of a failed job.
type Job struct {
	JobID      string          `json:"job_id"`
	Kind       string          `json:"kind"`
	Repo       string          `json:"repo"`
	State      string          `json:"state"`
	Progress   json.RawMessage `json:"progress,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      *JobError       `json:"error,omitempty"`
	CreatedBy  string          `json:"created_by,omitempty"`
	CreatedAt  string          `json:"created_at"`
	StartedAt  *string         `json:"started_at,omitempty"`
	FinishedAt *string         `json:"finished_at,omitempty"`

	Raw json.RawMessage `json:"-"`
}

// Done reports whether the job has finished, either way.
func (j *Job) Done() bool { return j.State == "succeeded" || j.State == "failed" }

// JobError is the error object of a failed job.
type JobError struct {
	Code      string          `json:"code"`
	Message   string          `json:"message"`
	Next      []string        `json:"next"`
	Retryable bool            `json:"retryable"`
	Details   json.RawMessage `json:"details,omitempty"`
}

// ListEvents pulls events after q.After, oldest first: GET /events. With
// q.Wait > 0 the server holds the call until an event arrives or the wait
// ends.
func (c *Client) ListEvents(ctx context.Context, r EventQuery) (*EventList, error) {
	q := url.Values{}
	if r.After > 0 {
		q.Set("after", strconv.FormatInt(r.After, 10))
	}
	setIf(q, "types", strings.Join(r.Types, ","))
	setIf(q, "prefix", r.Prefix)
	if r.Wait > 0 {
		q.Set("wait", strconv.Itoa(r.Wait))
	}
	if r.Limit > 0 {
		q.Set("limit", strconv.Itoa(r.Limit))
	}
	var out EventList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/events", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// CreateWebhook registers a push URL: POST /webhooks (admin).
func (c *Client) CreateWebhook(ctx context.Context, r CreateWebhookRequest, idemKey string) (*WebhookCreated, error) {
	var out WebhookCreated
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/webhooks", body: r,
		idemKey: c.idemKey(idemKey), want: http.StatusCreated}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ListWebhooks lists push URLs: GET /webhooks (admin).
func (c *Client) ListWebhooks(ctx context.Context) (*WebhookList, error) {
	var out WebhookList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/webhooks"}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// DeleteWebhook deletes a push URL: DELETE /webhooks/{id} (admin, 204).
func (c *Client) DeleteWebhook(ctx context.Context, hookID, idemKey string) error {
	_, err := c.do(ctx, call{method: http.MethodDelete, path: "/webhooks/" + url.PathEscape(hookID),
		idemKey: c.idemKey(idemKey), want: http.StatusNoContent}, nil)
	return err
}

// StartImport queues a git import: POST /imports (admin, 202).
func (c *Client) StartImport(ctx context.Context, r StartImportRequest, idemKey string) (*Job, error) {
	return c.startJob(ctx, "/imports", r, idemKey)
}

// StartExport queues a git export: POST /exports (admin, 202).
func (c *Client) StartExport(ctx context.Context, r StartExportRequest, idemKey string) (*Job, error) {
	return c.startJob(ctx, "/exports", r, idemKey)
}

func (c *Client) startJob(ctx context.Context, path string, body any, idemKey string) (*Job, error) {
	var out Job
	res, err := c.do(ctx, call{method: http.MethodPost, path: path, body: body,
		idemKey: c.idemKey(idemKey), want: http.StatusAccepted}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// GetJob reads a job: GET /imports/{id} when kind is "import", else
// GET /exports/{id}.
func (c *Client) GetJob(ctx context.Context, kind, jobID string) (*Job, error) {
	base := "/exports/"
	if kind == "import" {
		base = "/imports/"
	}
	var out Job
	res, err := c.do(ctx, call{method: http.MethodGet, path: base + url.PathEscape(jobID)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}
