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
	// Reuploaded is true when uploads:check said so but the changes then
	// answered BLOB_MISSING, so WriteChangesAfterUpload sent the content
	// after all (Skipped is then false).
	Reuploaded bool
	// Multipart is true when the content went up as a multipart upload
	// (over MaxUploadSize).
	Multipart bool
	// Upload is the PUT's answer, or the verified multipart upload; nil
	// when Skipped.
	Upload *Upload
}

// UploadFile makes the size bytes of r available to the draft as the
// content of path, so a Change can name it by NewBlob (7.3 steps 1 and 2):
// it hashes r, asks uploads:check, and unless the draft already has the
// content sends it: up to MaxUploadSize with PUT /drafts/{id}/uploads/{sha256},
// larger content up to MaxMultipartSize as a multipart upload (D46), which
// returns once humd has verified it.
//
// r is read from offset 0 once to hash and once more for each send; the
// content is never held in memory, so a 2 GiB file costs a few copy
// buffers. A multipart upload reads its parts with section readers, several
// at once (Client.UploadConcurrency). path matters to uploads:check and
// uploads:start (write permission on it). Content over MaxMultipartSize is
// refused before anything is sent.
func (c *Client) UploadFile(ctx context.Context, draftID, path string, r io.ReaderAt, size int64) (*FileUpload, error) {
	if size < 0 {
		return nil, &Error{Code: apierr.InvalidArgument, Local: true, Message: fmt.Sprintf("bad content size %d", size)}
	}
	if size > MaxMultipartSize {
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
	if err := c.sendFile(ctx, draftID, path, out, r); err != nil {
		return nil, err
	}
	return out, nil
}

// sendFile sends the content up describes, by PUT or as a multipart
// upload, and records the answer in up.
func (c *Client) sendFile(ctx context.Context, draftID, path string, up *FileUpload, r io.ReaderAt) error {
	if up.Size > MaxUploadSize {
		up.Multipart = true
		return c.uploadMultipart(ctx, draftID, path, r, up)
	}
	res, err := c.putContent(ctx, draftID, up.SHA256, r, up.Size)
	if err != nil {
		return err
	}
	if res.SHA256 != "" && res.SHA256 != up.SHA256 {
		return &Error{Code: apierr.Internal, Local: true,
			Message: fmt.Sprintf("server staged %s for an upload of %s", res.SHA256, up.SHA256)}
	}
	up.Upload = res
	return nil
}

// WriteChangesAfterUpload posts req, whose changes name up's content by
// NewBlob, after UploadFile made it available to the draft (7.3 step 3).
//
// uploads:check is only advice: when it said the draft already had the
// content (up.Skipped) but the changes answer BLOB_MISSING for it, the
// content is not available to this draft after all. That is the answer
// once new_blob accepts only this draft's own uploads (#94), or when the
// content was reclaimed between the check and the changes (7.3). Then the
// content is uploaded once, from r as UploadFile read it, and the changes
// are posted once more. The second post carries a key derived from the
// first: the first key's BLOB_MISSING is a stored idempotent result (D21)
// and would only be replayed, and deriving it keeps a rerun of the same
// command with the same --idempotency-key idempotent. When the
// BLOB_MISSING says the content is in a multipart upload of the draft
// being read back (state received, D46), the client waits for that upload
// instead of sending the content again.
func (c *Client) WriteChangesAfterUpload(ctx context.Context, draftID string, req ChangesRequest, idemKey string, up *FileUpload, r io.ReaderAt) (*RevisionResult, error) {
	key := c.idemKey(idemKey)
	res, err := c.WriteChanges(ctx, draftID, req, key)
	if err == nil || up == nil || !up.Skipped || !blobMissingFor(err, up.SHA256) {
		return res, err
	}
	if id, state := pendingUpload(err, up.SHA256); id != "" && state == "received" {
		// A multipart upload of this content is joined and being read
		// back (D46): wait for it instead of sending the content again.
		c.logf("hum: changes: %s is still being verified in upload %s; waiting for it", up.SHA256, id)
		m := &multipart{c: c, draftID: draftID, path: changePath(req, up.SHA256), r: r, up: up}
		st, werr := m.waitVerified(ctx, &Upload{UploadID: id, SHA256: up.SHA256, Size: up.Size, State: state})
		if werr == nil {
			up.Upload = st
			return c.WriteChanges(ctx, draftID, req, RetryKey(key))
		}
		c.logf("hum: upload %s: %v; uploading the content again", id, werr)
	}
	c.logf("hum: changes: BLOB_MISSING for %s although uploads:check said draft %s has it; uploading it", up.SHA256, draftID)
	if err := c.sendFile(ctx, draftID, changePath(req, up.SHA256), up, r); err != nil {
		return nil, err
	}
	up.Skipped, up.Reuploaded = false, true
	res, err = c.WriteChanges(ctx, draftID, req, RetryKey(key))
	return res, noteReuploaded(err, up.SHA256)
}

// changePath is the path of the change in req that names blob, which
// uploads:start checks write permission on.
func changePath(req ChangesRequest, blob string) string {
	for _, ch := range req.Changes {
		if ch.NewBlob == blob {
			return ch.Path
		}
	}
	return ""
}

// noteReuploaded marks a BLOB_MISSING that came back for blob even after
// it was uploaded once more, so the message says the retry already ran.
func noteReuploaded(err error, blob string) error {
	if blobMissingFor(err, blob) {
		ce, _ := AsError(err)
		ce.Message += " (already uploaded once more after uploads:check skipped it)"
	}
	return err
}

// blobMissingFor reports whether err is humd's BLOB_MISSING for blob: its
// details list blob as missing, or list nothing.
func blobMissingFor(err error, blob string) bool {
	ce, ok := AsError(err)
	if !ok || ce.Local || ce.Code != apierr.BlobMissing {
		return false
	}
	var det struct {
		Missing []struct {
			SHA256 string `json:"sha256"`
		} `json:"missing"`
	}
	if len(ce.Details) == 0 || json.Unmarshal(ce.Details, &det) != nil || len(det.Missing) == 0 {
		return true
	}
	for _, m := range det.Missing {
		if m.SHA256 == blob {
			return true
		}
	}
	return false
}

// pendingUpload returns the unverified multipart upload a BLOB_MISSING
// names for blob (MissingContent.upload_id and state), if any.
func pendingUpload(err error, blob string) (id, state string) {
	ce, ok := AsError(err)
	if !ok || ce.Local || ce.Code != apierr.BlobMissing {
		return "", ""
	}
	var det struct {
		Missing []struct {
			SHA256   string `json:"sha256"`
			UploadID string `json:"upload_id"`
			State    string `json:"state"`
		} `json:"missing"`
	}
	if json.Unmarshal(ce.Details, &det) != nil {
		return "", ""
	}
	for _, m := range det.Missing {
		if m.SHA256 == blob && m.UploadID != "" {
			return m.UploadID, m.State
		}
	}
	return "", ""
}

// RetryKey derives the Idempotency-Key of a request sent again after the
// first one under key got a stored answer that no longer holds (see
// WriteChangesAfterUpload). The same key always gives the same result,
// within the API's 200 characters.
func RetryKey(key string) string {
	sum := sha256.Sum256([]byte("hum retry\n" + key))
	return "retry-" + hex.EncodeToString(sum[:16])
}

// TooLargeForUpload is the local TOO_LARGE error for content of size bytes
// at path, over what one file may be (MaxMultipartSize).
func TooLargeForUpload(path string, size int64) *Error {
	details, _ := json.Marshal(map[string]int64{"limit": MaxMultipartSize, "actual": size})
	return &Error{Code: apierr.TooLarge, Local: true, Details: details,
		Message: fmt.Sprintf("%s is %d bytes; one file is at most 2 GiB (%d bytes)", path, size, MaxMultipartSize)}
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
		if ctx.Err() != nil {
			return nil, apiErr
		}
		if apiErr.Code == apierr.HashMismatch || (apiErr.Local && apiErr.Status == 0) {
			// HASH_MISMATCH is retryable for bytes damaged on the way, and
			// a transport error for a dropped connection; neither is when
			// the content itself changed since it was hashed, which every
			// retry would send again. A file cut short while being sent
			// shows up as a transport error (body shorter than its
			// Content-Length), so both re-hash first.
			if changedSince(r, size, blob) {
				return nil, &Error{Code: apierr.InvalidArgument, Local: true, Attempts: attempt,
					Message: "the content changed while it was being uploaded; run the command again"}
			}
		}
		if attempt > maxRetries || !shouldRetry(apiErr, attempt) {
			return nil, apiErr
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

// changedSince reports whether the size bytes of r that an upload sends
// no longer hash to blob, or can no longer be read in full (a file cut
// short). Bytes past size are never sent, so a file that only grew counts
// as unchanged.
func changedSince(r io.ReaderAt, size int64, blob string) bool {
	now, n, err := HashContent(io.NewSectionReader(r, 0, size))
	return err != nil || n != size || now != blob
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
