package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/airingursb/hum/internal/apierr"
)

// UploadProbe is one item of POST /drafts/{id}/uploads:check.
type UploadProbe struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// UploadNeed is one item of its answer; Need is true when the content still
// has to be uploaded into the draft.
type UploadNeed struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Need   bool   `json:"need"`
}

// CheckUploads asks which contents the draft still needs uploaded
// (POST /drafts/{id}/uploads:check, 7.3 step 1). It is a read-only POST, so
// it carries no Idempotency-Key; the key needs write on every path.
func (c *Client) CheckUploads(ctx context.Context, draftID string, items []UploadProbe) ([]UploadNeed, error) {
	var out struct {
		Items []UploadNeed `json:"items"`
	}
	_, err := c.do(ctx, call{method: http.MethodPost, path: "/drafts/" + url.PathEscape(draftID) + "/uploads:check",
		body: map[string]any{"items": items}, want: http.StatusOK}, &out)
	if err != nil {
		return nil, err
	}
	return out.Items, nil
}

// HashContent reads r to its end and returns its content hash as the API
// writes it ("sha256:<hex>") and its length, without keeping it in memory.
func HashContent(r io.Reader) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return "", n, err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), n, nil
}

// FileUpload is what UploadFile did.
type FileUpload struct {
	// SHA256 is the content hash, for Change.NewBlob.
	SHA256 string
	Size   int64
	// Skipped is true when uploads:check answered that the draft already
	// has the content, so nothing was sent.
	Skipped bool
	// Upload is the PUT's answer; nil when Skipped.
	Upload *Upload
}

// UploadFile makes the size bytes of r available to the draft as the
// content of path, so a Change can name it by NewBlob (7.3 steps 1 and 2):
// it hashes r, asks uploads:check, and sends r with
// PUT /drafts/{id}/uploads/{sha256} unless the draft already has it.
//
// r is read from offset 0 once to hash and once more for each PUT attempt;
// the content is never held in memory, so a 100 MB file costs a copy
// buffer. path only matters to uploads:check (write permission on it).
// Content over MaxUploadSize is refused before anything is sent: larger
// files need the multipart uploads of #85.
func (c *Client) UploadFile(ctx context.Context, draftID, path string, r io.ReaderAt, size int64) (*FileUpload, error) {
	if size < 0 {
		return nil, &Error{Code: apierr.InvalidArgument, Local: true, Message: fmt.Sprintf("bad content size %d", size)}
	}
	if size > MaxUploadSize {
		return nil, TooLargeForUpload(path, size)
	}
	blob, n, err := HashContent(io.NewSectionReader(r, 0, size))
	if err != nil {
		return nil, &Error{Code: apierr.InvalidArgument, Local: true, Message: fmt.Sprintf("read content of %s: %v", path, err)}
	}
	if n != size {
		return nil, &Error{Code: apierr.InvalidArgument, Local: true,
			Message: fmt.Sprintf("content of %s is %d bytes, not the %d expected (did it change while being read?)", path, n, size)}
	}
	out := &FileUpload{SHA256: blob, Size: size}
	needs, err := c.CheckUploads(ctx, draftID, []UploadProbe{{Path: path, SHA256: blob, Size: size}})
	if err != nil {
		return nil, err
	}
	need := true // an answer that leaves the item out means upload it
	for _, it := range needs {
		if it.SHA256 == blob {
			need = it.Need
		}
	}
	if !need {
		out.Skipped = true
		return out, nil
	}
	up, err := c.putContent(ctx, draftID, blob, r, size)
	if err != nil {
		return nil, err
	}
	if up.SHA256 != "" && up.SHA256 != blob {
		return nil, &Error{Code: apierr.Internal, Local: true,
			Message: fmt.Sprintf("server staged %s for an upload of %s", up.SHA256, blob)}
	}
	out.Upload = up
	return out, nil
}

// TooLargeForUpload is the local TOO_LARGE error for content of size bytes
// at path, over what one upload may carry.
func TooLargeForUpload(path string, size int64) *Error {
	details, _ := json.Marshal(map[string]int64{"limit": MaxUploadSize, "actual": size})
	return &Error{Code: apierr.TooLarge, Local: true, Details: details,
		Message: fmt.Sprintf("%s is %d bytes; one upload is at most 100 MB (%d bytes): larger files need multipart uploads, not built yet (#85)",
			path, size, MaxUploadSize)}
}

// putContent sends PUT /drafts/{id}/uploads/{sha256} with the body read
// straight from r, retrying like do (the package comment). Uploads are
// content-addressed, so no Idempotency-Key.
func (c *Client) putContent(ctx context.Context, draftID, blob string, r io.ReaderAt, size int64) (*Upload, error) {
	path := "/drafts/" + url.PathEscape(draftID) + "/uploads/" + url.PathEscape(blob)
	target := c.Server + "/api/v1" + path
	maxRetries := max(c.MaxRetries, 0)
	for attempt := 1; ; attempt++ {
		res, apiErr := c.putOnce(ctx, target, r, size)
		if apiErr == nil {
			var out Upload
			if err := json.Unmarshal(res.body, &out); err != nil {
				return nil, &Error{Status: res.status, Code: apierr.Internal, Local: true, Attempts: attempt,
					Message: fmt.Sprintf("cannot decode response of PUT %s: %v", path, err)}
			}
			out.Raw = res.body
			return &out, nil
		}
		apiErr.Attempts = attempt
		if ctx.Err() != nil || attempt > maxRetries || !shouldRetry(apiErr, attempt) {
			return nil, apiErr
		}
		if apiErr.Code == apierr.HashMismatch {
			// Retryable for bytes damaged on the way; not when the content
			// itself changed since it was hashed, which every retry would
			// send again.
			if now, _, err := HashContent(io.NewSectionReader(r, 0, size)); err != nil || now != blob {
				return nil, &Error{Code: apierr.InvalidArgument, Local: true, Attempts: attempt,
					Message: "the content changed while it was being uploaded; run the command again"}
			}
		}
		wait := apiErr.RetryAfter
		if wait <= 0 {
			wait = c.backoff(attempt)
		}
		wait = min(wait, MaxRetryAfter)
		c.logf("hum: PUT %s: %s; retry %d/%d in %s", path, apiErr.Code, attempt, maxRetries, wait)
		if err := c.sleep(ctx, wait); err != nil {
			return nil, apiErr
		}
	}
}

func (c *Client) putOnce(ctx context.Context, target string, r io.ReaderAt, size int64) (*result, *Error) {
	var body io.Reader = http.NoBody
	if size > 0 {
		body = io.NewSectionReader(r, 0, size)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, body)
	if err != nil {
		return nil, &Error{Code: apierr.InvalidArgument, Local: true, Message: err.Error()}
	}
	req.ContentLength = size
	req.GetBody = func() (io.ReadCloser, error) {
		if size == 0 {
			return http.NoBody, nil
		}
		return io.NopCloser(io.NewSectionReader(r, 0, size)), nil
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", c.userAgent())
	if c.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.Key)
	}
	c.logf("hum: PUT %s (%d bytes)", target, size)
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
