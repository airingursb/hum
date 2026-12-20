package client

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/airingursb/hum/internal/apierr"
)

// Helpers for hum follow (20.2, proposal #180): the head of a line, the
// bytes of a read file, and the signed download of a large one.

// HeadSeq returns the head seq of line ref ("main") from GET /refs.
func (c *Client) HeadSeq(ctx context.Context, ref string) (int64, error) {
	rl, err := c.Refs(ctx)
	if err != nil {
		return 0, err
	}
	for _, r := range rl.Refs {
		if r.Name == ref {
			return r.HeadSeq, nil
		}
	}
	return 0, &Error{Code: apierr.NotFound, Local: true, Message: "GET /refs has no line " + ref,
		Next: []string{"hum refs"}}
}

// FileBytes returns the inline content of f: Content for text, ContentB64
// decoded for binary. ok is false when the server sent a DownloadURL (or
// nothing) instead.
func FileBytes(f FileResult) (data []byte, ok bool, err error) {
	switch {
	case f.Content != nil:
		return []byte(*f.Content), true, nil
	case f.ContentB64 != nil:
		data, err := base64.StdEncoding.DecodeString(*f.ContentB64)
		if err != nil {
			return nil, false, fmt.Errorf("%s: bad content_b64: %w", f.Path, err)
		}
		return data, true, nil
	case f.Size == 0 && f.DownloadURL == "" && f.Exists:
		// an empty file may come back with no content member
		return []byte{}, true, nil
	}
	return nil, false, nil
}

// OpenDownload starts a GET of a FileResult.DownloadURL, which is signed and
// valid for 5 minutes. It sends no key: the URL carries its own grant and
// may point at another host. A relative URL is taken against Server; only
// http and https are fetched (file:, ftp: and the like are refused). The
// call is not retried; an expired URL comes back as an *Error with the HTTP
// status (403 or 410 usually), and the caller asks for a fresh one.
func (c *Client) OpenDownload(ctx context.Context, rawURL string) (io.ReadCloser, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, &Error{Code: apierr.InvalidArgument, Local: true, Message: "bad download_url: " + err.Error()}
	}
	if !u.IsAbs() {
		base, err := url.Parse(c.Server + "/")
		if err != nil {
			return nil, &Error{Code: apierr.InvalidArgument, Local: true, Message: "bad server address: " + err.Error()}
		}
		u = base.ResolveReference(u)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, &Error{Code: apierr.InvalidArgument, Local: true,
			Message: fmt.Sprintf("download_url has scheme %q; only http and https are followed", u.Scheme)}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, &Error{Code: apierr.InvalidArgument, Local: true, Message: err.Error()}
	}
	req.Header.Set("User-Agent", c.userAgent())
	c.logf("hum: GET %s (download)", u.Redacted())
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, &Error{Code: apierr.Unavailable, Local: true, Retryable: true,
			Message: fmt.Sprintf("download: %v", err)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		e := decodeError(resp, data)
		e.Message = "download: " + e.Message
		return nil, e
	}
	return resp.Body, nil
}
