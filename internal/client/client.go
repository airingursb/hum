// Package client is a small typed HTTP client for humd's /api/v1 (design
// section 9, api/openapi.yaml). It is shared by the hum CLI and, later, by
// "hum mcp".
//
// What it does for every call:
//   - sends "Authorization: Bearer <key>" and a "hum/<version>" User-Agent (9.1);
//   - sends an Idempotency-Key on every write and reuses the same key on
//     every retry of that call (9.6);
//   - retries errors that are safe to repeat, as marked retryable in
//     internal/apierr, or with HTTP 429/503 for codes it does not know
//     (9.7), at most MaxRetries times, honouring Retry-After;
//   - decodes the 9.7 error object into *Error.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/apierr"
)

// Version is the client version sent in User-Agent.
const Version = "0.1.0"

// DefaultMaxRetries is how often a retryable call is repeated before the
// error is returned (9.10, D26: initial value 3).
const DefaultMaxRetries = 3

// MaxRetryAfter caps how long one wait may last, whatever Retry-After says,
// so a CLI call never hangs for long.
const MaxRetryAfter = 60 * time.Second

// Client calls /api/v1 on one humd.
type Client struct {
	// Server is the base address of humd, e.g. "https://hum.example.com",
	// without "/api/v1".
	Server string
	// Key is the access key, "hum_...".
	Key string
	// HTTP is the underlying client; nil means http.DefaultClient.
	HTTP *http.Client
	// UserAgent overrides the default "hum/<Version> (go)".
	UserAgent string
	// MaxRetries is the number of retries after the first try; negative
	// means none. New sets DefaultMaxRetries.
	MaxRetries int
	// Backoff gives the wait before retry n (1-based) when the server sent
	// no Retry-After. nil means exponential backoff from 250 ms with jitter.
	Backoff func(retry int) time.Duration
	// Sleep waits d or until ctx is done; nil means a timer. Tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error
	// NewIdempotencyKey makes a key for a write that was given none; nil
	// means NewULID.
	NewIdempotencyKey func() string
	// Logf, if set, receives one line per attempt (hum -v).
	Logf func(format string, args ...any)
	// Progress, if set, is told how a multipart upload of UploadFile goes
	// (after each part, and when it is being verified and done), from the
	// goroutine that called UploadFile.
	Progress func(UploadProgress)
	// UploadConcurrency is how many parts of a multipart upload are sent
	// at once; 0 means DefaultUploadConcurrency.
	UploadConcurrency int
}

// New returns a client for server using key.
func New(server, key string) *Client {
	return &Client{Server: strings.TrimRight(server, "/"), Key: key, MaxRetries: DefaultMaxRetries}
}

// Error is an error returned by humd (the 9.7 error object), or made up by
// the client when the server could not be reached (Local).
type Error struct {
	Status    int             // HTTP status; 0 when the server was not reached
	Code      apierr.Code     // e.g. MERGE_CONFLICT
	Message   string          // human-readable; never parse it
	Next      []string        // copyable next commands
	Details   json.RawMessage // code-specific object; "{}" when empty
	RequestID string          // same as X-Request-Id
	Retryable bool            // as sent by the server
	// RetryAfter is the parsed Retry-After header, 0 when absent.
	RetryAfter time.Duration
	// Attempts is how many times the call was sent.
	Attempts int
	// Local is true when the client made this error up (network failure,
	// non-JSON error body), not humd.
	Local bool
	// Raw is the "error" member exactly as humd sent it; nil when Local.
	Raw json.RawMessage
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("%s (HTTP %d): %s", e.Code, e.Status, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// ExitCode is the hum CLI exit code for this error (9.10).
func (e *Error) ExitCode() int { return apierr.ExitCode(e.Code, e.Status) }

// Object returns the error as the 9.7 error object, ready to print: the
// server's object unchanged when there is one, else one built from the
// fields.
func (e *Error) Object() any {
	if len(e.Raw) > 0 {
		return e.Raw
	}
	obj := errorObject{Code: e.Code, Message: e.Message, Next: e.Next, Details: e.Details,
		RequestID: e.RequestID, Retryable: e.Retryable}
	if obj.Next == nil {
		obj.Next = []string{}
	}
	if len(obj.Details) == 0 {
		obj.Details = json.RawMessage("{}")
	}
	return obj
}

// errorObject is the 9.7 error object in its documented field order.
type errorObject struct {
	Code      apierr.Code     `json:"code"`
	Message   string          `json:"message"`
	Next      []string        `json:"next"`
	Details   json.RawMessage `json:"details"`
	RequestID string          `json:"request_id,omitempty"`
	Retryable bool            `json:"retryable"`
}

// AsError returns err as *Error if it is one.
func AsError(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}

// call describes one API request.
type call struct {
	method  string
	path    string // under /api/v1, e.g. "/files"
	query   url.Values
	body    any    // JSON-encoded once; nil sends no body
	raw     []byte // sent as is with rawType instead of body, when not nil
	rawType string // Content-Type of raw
	idemKey string // non-empty for writes
	want    int    // expected success status; 0 means any 2xx
}

// result is a successful response.
type result struct {
	status int
	header http.Header
	body   []byte
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) userAgent() string {
	if c.UserAgent != "" {
		return c.UserAgent
	}
	return "hum/" + Version + " (go)"
}

func (c *Client) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) backoff(retry int) time.Duration {
	if c.Backoff != nil {
		return c.Backoff(retry)
	}
	d := 250 * time.Millisecond << (retry - 1)
	return d + rand.N(d/2+1)
}

func (c *Client) idemKey(given string) string {
	if given != "" {
		return given
	}
	if c.NewIdempotencyKey != nil {
		return c.NewIdempotencyKey()
	}
	return NewULID()
}

// do sends the call, retrying as described in the package comment, and
// decodes a successful body into out when out is not nil.
func (c *Client) do(ctx context.Context, cl call, out any) (*result, error) {
	var payload []byte
	if cl.raw != nil {
		payload = cl.raw
	} else if cl.body != nil {
		var err error
		if payload, err = json.Marshal(cl.body); err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
	}
	target := c.Server + "/api/v1" + cl.path
	if len(cl.query) > 0 {
		target += "?" + cl.query.Encode()
	}

	maxRetries := c.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	var lastErr *Error
	for attempt := 1; ; attempt++ {
		res, apiErr := c.once(ctx, cl, target, payload)
		if apiErr == nil {
			if cl.want != 0 && res.status != cl.want {
				c.logf("hum: %s %s: unexpected status %d", cl.method, cl.path, res.status)
			}
			if out != nil {
				if err := json.Unmarshal(res.body, out); err != nil {
					return res, &Error{Status: res.status, Code: apierr.Internal, Local: true, Attempts: attempt,
						Message: fmt.Sprintf("cannot decode response of %s %s: %v", cl.method, cl.path, err)}
				}
			}
			return res, nil
		}
		apiErr.Attempts = attempt
		lastErr = apiErr
		if ctx.Err() != nil {
			return nil, lastErr
		}
		retry := attempt // the retry this would be
		if retry > maxRetries || !shouldRetry(apiErr, retry) {
			return nil, lastErr
		}
		wait := apiErr.RetryAfter
		if wait <= 0 {
			wait = c.backoff(retry)
		}
		if wait > MaxRetryAfter {
			wait = MaxRetryAfter
		}
		c.logf("hum: %s %s: %s; retry %d/%d in %s", cl.method, cl.path, apiErr.Code, retry, maxRetries, wait)
		if err := c.sleep(ctx, wait); err != nil {
			return nil, lastErr
		}
	}
}

// shouldRetry reports whether a failed call may be sent again unchanged.
// Known codes follow apierr.Specs; INTERNAL is retried only once ("writes
// may be retried once", 9.7). Unknown codes are retried on 429 and 503 only.
func shouldRetry(e *Error, retry int) bool {
	if spec, ok := apierr.Specs[e.Code]; ok {
		if e.Code == apierr.Internal {
			return spec.Retryable && retry <= 1
		}
		return spec.Retryable
	}
	return e.Status == http.StatusTooManyRequests || e.Status == http.StatusServiceUnavailable
}

// once sends one attempt.
func (c *Client) once(ctx context.Context, cl call, target string, payload []byte) (*result, *Error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, cl.method, target, body)
	if err != nil {
		return nil, &Error{Code: apierr.InvalidArgument, Local: true, Message: err.Error()}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent())
	if c.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.Key)
	}
	switch {
	case cl.raw != nil:
		req.Header.Set("Content-Type", cl.rawType)
	case payload != nil:
		req.Header.Set("Content-Type", "application/json")
	}
	if cl.idemKey != "" {
		req.Header.Set("Idempotency-Key", cl.idemKey)
	}
	c.logf("hum: %s %s", cl.method, target)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, &Error{Code: apierr.Unavailable, Local: true, Retryable: true,
			Message: fmt.Sprintf("cannot reach %s: %v", c.Server, err),
			Next:    []string{"check HUM_SERVER, then retry the same command"}}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &Error{Status: resp.StatusCode, Code: apierr.Unavailable, Local: true, Retryable: true,
			Message: fmt.Sprintf("reading response: %v", err)}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return &result{status: resp.StatusCode, header: resp.Header, body: data}, nil
	}
	return nil, decodeError(resp, data)
}

// decodeError turns a non-2xx response into *Error. A body that is not the
// 9.7 object (a proxy page, say) gets a code chosen from the HTTP status.
func decodeError(resp *http.Response, data []byte) *Error {
	var env struct {
		Error json.RawMessage `json:"error"`
	}
	var obj errorObject
	e := &Error{Status: resp.StatusCode, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	if json.Unmarshal(data, &env) == nil && len(env.Error) > 0 &&
		json.Unmarshal(env.Error, &obj) == nil && obj.Code != "" {
		e.Code = obj.Code
		e.Message = obj.Message
		e.Next = obj.Next
		e.Details = obj.Details
		e.RequestID = obj.RequestID
		e.Retryable = obj.Retryable
		e.Raw = env.Error
	} else {
		e.Local = true
		e.Code = codeForStatus(resp.StatusCode)
		e.Message = fmt.Sprintf("HTTP %d without a hum error object: %s", resp.StatusCode, snippet(data))
		if spec, ok := apierr.Specs[e.Code]; ok {
			e.Retryable = spec.Retryable
		}
	}
	if e.RequestID == "" {
		e.RequestID = resp.Header.Get("X-Request-Id")
	}
	return e
}

func codeForStatus(status int) apierr.Code {
	switch {
	case status == http.StatusUnauthorized:
		return apierr.Unauthenticated
	case status == http.StatusNotFound:
		return apierr.NotFound
	case status == http.StatusTooManyRequests:
		return apierr.RateLimited
	case status == http.StatusServiceUnavailable:
		return apierr.Unavailable
	case status >= 400 && status < 500:
		return apierr.InvalidArgument
	default:
		return apierr.Internal
	}
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		cut := 200
		for i := 0; i < utf8.UTFMax && !utf8.RuneStart(s[cut]); i++ {
			cut-- // do not split a multi-byte character
		}
		s = s[:cut] + "..."
	}
	if s == "" {
		s = "(empty body)"
	}
	return s
}

// parseRetryAfter reads delay-seconds or an HTTP date.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil {
		if n < 0 {
			return 0
		}
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
