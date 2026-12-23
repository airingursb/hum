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

// Upload is one upload of a draft (schema Upload): the answer of
// PUT /drafts/{id}/uploads/{sha256} and of the multipart calls.
type Upload struct {
	UploadID string `json:"upload_id"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	IsText   bool   `json:"is_text"`
	// State is receiving, received, verified, attached or void.
	State string `json:"state"`

	// Multipart uploads only (D46): the part plan, the deadline to
	// complete, when humd verified the content, and why it is void.
	PartSize   int64  `json:"part_size,omitempty"`
	PartCount  int    `json:"part_count,omitempty"`
	ExpiresAt  string `json:"expires_at,omitempty"`
	VerifiedAt string `json:"verified_at,omitempty"`
	VoidReason string `json:"void_reason,omitempty"`
	// Error is the 9.7 error object (HASH_MISMATCH) of a read-back that
	// found other content than declared.
	Error json.RawMessage `json:"error,omitempty"`

	Raw []byte `json:"-"`
}

// MaxUploadSize is the largest content one PUT may carry (openapi
// uploadContent: Content-Length <= 100 MB). UploadFile sends larger
// content, up to MaxMultipartSize, as a multipart upload.
const MaxUploadSize = 100 << 20

// BlobOf returns the content hash of data as the API writes it,
// "sha256:<hex>".
func BlobOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// UploadContent stages data in the draft's upload area:
// PUT /drafts/{id}/uploads/{sha256}. A Change can then name it by NewBlob.
// Uploads are content-addressed, so they carry no Idempotency-Key and are
// safe to retry (a repeat answers 200).
func (c *Client) UploadContent(ctx context.Context, draftID string, data []byte) (*Upload, error) {
	if len(data) > MaxUploadSize {
		return nil, &Error{Code: apierr.TooLarge, Local: true,
			Message: fmt.Sprintf("content is %d bytes; one upload is at most %d in v0.1", len(data), MaxUploadSize)}
	}
	blob := BlobOf(data)
	var out Upload
	res, err := c.do(ctx, call{method: http.MethodPut,
		path: "/drafts/" + url.PathEscape(draftID) + "/uploads/" + url.PathEscape(blob),
		raw:  data, rawType: "application/octet-stream"}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Download fetches a file's download_url (files over 1 MB, 9.2). The URL is
// signed, so the access key is not sent with it. When blob is not empty the
// content must hash to it.
func (c *Client) Download(ctx context.Context, downloadURL, blob string) ([]byte, error) {
	u, err := url.Parse(downloadURL)
	if err != nil {
		return nil, &Error{Code: apierr.Internal, Local: true, Message: "bad download_url from server: " + err.Error()}
	}
	if !u.IsAbs() {
		base, err := url.Parse(c.Server + "/")
		if err != nil {
			return nil, &Error{Code: apierr.Internal, Local: true, Message: "bad server address: " + err.Error()}
		}
		u = base.ResolveReference(u)
	}
	var lastErr error
	for attempt := 0; attempt <= max(c.MaxRetries, 0); attempt++ {
		if attempt > 0 {
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				break
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, &Error{Code: apierr.Internal, Local: true, Message: "bad download_url from server: " + err.Error()}
		}
		req.Header.Set("User-Agent", c.userAgent())
		c.logf("hum: GET %s (download)", u.Redacted())
		resp, err := c.httpClient().Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
				continue
			}
			break
		}
		if blob != "" && BlobOf(data) != blob {
			return nil, &Error{Code: apierr.Internal, Local: true,
				Message: fmt.Sprintf("downloaded content hashes to %s, want %s", BlobOf(data), blob)}
		}
		return data, nil
	}
	return nil, &Error{Code: apierr.Unavailable, Local: true, Retryable: true,
		Message: fmt.Sprintf("download failed: %v", lastErr), Next: []string{"retry the same command (download links last 5 minutes)"}}
}
