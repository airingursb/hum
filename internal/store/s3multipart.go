package store

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// S3Store multipart uploads (proposal 3a, 4.1-4.3): CreateMultipartUpload,
// presigned UploadPart URLs on PublicEndpoint, ListParts,
// CompleteMultipartUpload, AbortMultipartUpload, ListMultipartUploads, and
// ListObjectsV2 for the Reaper. Responses are parsed from a size-limited
// stream; one page holds at most 1000 entries.

var (
	_ MultipartStore = (*S3Store)(nil)
	_ ObjectLister   = (*S3Store)(nil)
)

// maxListBody bounds one list/complete answer (1000 entries are ~300 KB).
const maxListBody = 8 << 20

func decodeXML(resp *http.Response, v any, op, key string) error {
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxListBody))
	if err != nil {
		return fmt.Errorf("store: s3 %s %s: %w", op, key, err)
	}
	// Complete (like Copy) can answer 200 and report the failure in the body.
	if bytes.Contains(b, []byte("<Error>")) {
		return parseS3Error(b, resp.StatusCode, op, key)
	}
	if err := xml.Unmarshal(b, v); err != nil {
		return fmt.Errorf("store: s3 %s %s: bad answer: %w", op, key, err)
	}
	return nil
}

// CreateMultipart starts an upload for key, which must be a staging key.
func (s *S3Store) CreateMultipart(ctx context.Context, key string) (string, error) {
	if err := checkStagingKey(key); err != nil {
		return "", err
	}
	hdr := http.Header{"Content-Type": {"application/octet-stream"}}
	resp, err := s.doQuery(ctx, http.MethodPost, key, url.Values{"uploads": {""}}, hdr, nil, 0)
	if err != nil {
		return "", err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return "", s3Error(resp, "CREATE MULTIPART", key)
	}
	var x struct {
		UploadID string `xml:"UploadId"`
	}
	if err := decodeXML(resp, &x, "CREATE MULTIPART", key); err != nil {
		return "", err
	}
	if x.UploadID == "" {
		return "", fmt.Errorf("store: s3 create multipart %s: no upload id in answer", key)
	}
	return x.UploadID, nil
}

// SignPart presigns PUT ?partNumber=&uploadId= on PublicEndpoint with
// host and content-length signed, so the URL takes exactly size bytes for
// exactly that part of that upload. It does not contact the server, so it
// cannot tell whether id is open; the checks against plan and the ttl cap
// (MultipartStore) are what bound the URL.
func (s *S3Store) SignPart(ctx context.Context, key, id string, plan PartPlan, partNumber int, size int64, ttl time.Duration) (SignedPart, error) {
	if err := checkStagingKey(key); err != nil {
		return SignedPart{}, err
	}
	if id == "" {
		return SignedPart{}, fmt.Errorf("%w: empty id", ErrNoSuchUpload)
	}
	ttl, err := checkPartArgs(plan, partNumber, size, ttl)
	if err != nil {
		return SignedPart{}, err
	}
	u := s.objectURL(s.public, key)
	u.RawQuery = url.Values{"partNumber": {strconv.Itoa(partNumber)}, "uploadId": {id}}.Encode()
	now := s.now()
	ln := strconv.FormatInt(size, 10)
	return SignedPart{
		PartNumber: partNumber,
		Method:     http.MethodPut,
		URL:        s.creds.presignHeaders(http.MethodPut, u, ttl, now, map[string]string{"content-length": ln}),
		Header:     http.Header{"Content-Length": {ln}},
		Expires:    now.UTC().Truncate(time.Second).Add(ttl),
	}, nil
}

// ListParts lists the parts S3 holds after marker.
func (s *S3Store) ListParts(ctx context.Context, key, id string, marker int) (PartPage, error) {
	if err := checkKey(key); err != nil {
		return PartPage{}, err
	}
	q := url.Values{"uploadId": {id}, "max-parts": {strconv.Itoa(listPartsPage)}}
	if marker > 0 {
		q.Set("part-number-marker", strconv.Itoa(marker))
	}
	resp, err := s.doQuery(ctx, http.MethodGet, key, q, nil, nil, 0)
	if err != nil {
		return PartPage{}, err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return PartPage{}, s3Error(resp, "LIST PARTS", key)
	}
	var x struct {
		IsTruncated          bool `xml:"IsTruncated"`
		NextPartNumberMarker int  `xml:"NextPartNumberMarker"`
		Parts                []struct {
			PartNumber   int       `xml:"PartNumber"`
			ETag         string    `xml:"ETag"`
			Size         int64     `xml:"Size"`
			LastModified time.Time `xml:"LastModified"`
		} `xml:"Part"`
	}
	if err := decodeXML(resp, &x, "LIST PARTS", key); err != nil {
		return PartPage{}, err
	}
	page := PartPage{Truncated: x.IsTruncated, NextMarker: x.NextPartNumberMarker}
	for _, p := range x.Parts {
		page.Parts = append(page.Parts, Part{Number: p.PartNumber, Size: p.Size, ETag: p.ETag, Modified: p.LastModified})
		if page.NextMarker < p.PartNumber {
			page.NextMarker = p.PartNumber
		}
	}
	return page, nil
}

// CompleteMultipart sends CompleteMultipartUpload for parts.
func (s *S3Store) CompleteMultipart(ctx context.Context, key, id string, parts []CompletedPart) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if len(parts) == 0 {
		return fmt.Errorf("%w: no parts", ErrBadParts)
	}
	var b bytes.Buffer
	b.WriteString(`<CompleteMultipartUpload xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	for i, p := range parts {
		if p.Number < 1 || p.Number > MaxParts || (i > 0 && p.Number <= parts[i-1].Number) {
			return fmt.Errorf("%w: part numbers must ascend within 1..%d", ErrBadParts, MaxParts)
		}
		etag := p.ETag
		if !strings.HasPrefix(etag, `"`) {
			etag = `"` + etag + `"`
		}
		b.WriteString("<Part><PartNumber>" + strconv.Itoa(p.Number) + "</PartNumber><ETag>")
		_ = xml.EscapeText(&b, []byte(etag))
		b.WriteString("</ETag></Part>")
	}
	b.WriteString(`</CompleteMultipartUpload>`)
	hdr := http.Header{"Content-Type": {"application/xml"}}
	resp, err := s.doQuery(ctx, http.MethodPost, key, url.Values{"uploadId": {id}}, hdr, bytes.NewReader(b.Bytes()), int64(b.Len()))
	if err != nil {
		return err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return s3Error(resp, "COMPLETE MULTIPART", key)
	}
	var x struct {
		Key string `xml:"Key"`
	}
	return decodeXML(resp, &x, "COMPLETE MULTIPART", key)
}

// AbortMultipart sends AbortMultipartUpload.
func (s *S3Store) AbortMultipart(ctx context.Context, key, id string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("%w: empty id", ErrNoSuchUpload)
	}
	resp, err := s.doQuery(ctx, http.MethodDelete, key, url.Values{"uploadId": {id}}, nil, nil, 0)
	if err != nil {
		return err
	}
	defer drain(resp)
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
		return nil
	}
	err = s3Error(resp, "ABORT MULTIPART", key)
	if e, ok := err.(*S3Error); ok && e.StatusCode == http.StatusNotFound && e.Code == "" {
		// Some servers answer a bare 404 for an unknown upload.
		e.Code = "NoSuchUpload"
	}
	return err
}

// ListMultipartUploads lists unfinished uploads under prefix.
func (s *S3Store) ListMultipartUploads(ctx context.Context, prefix, keyMarker, idMarker string) (UploadPage, error) {
	q := url.Values{"uploads": {""}, "max-uploads": {strconv.Itoa(listPartsPage)}}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if keyMarker != "" {
		q.Set("key-marker", keyMarker)
		if idMarker != "" {
			q.Set("upload-id-marker", idMarker)
		}
	}
	resp, err := s.doQuery(ctx, http.MethodGet, "", q, nil, nil, 0)
	if err != nil {
		return UploadPage{}, err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return UploadPage{}, s3Error(resp, "LIST UPLOADS", prefix)
	}
	var x struct {
		IsTruncated        bool   `xml:"IsTruncated"`
		NextKeyMarker      string `xml:"NextKeyMarker"`
		NextUploadIDMarker string `xml:"NextUploadIdMarker"`
		Uploads            []struct {
			Key       string    `xml:"Key"`
			UploadID  string    `xml:"UploadId"`
			Initiated time.Time `xml:"Initiated"`
		} `xml:"Upload"`
	}
	if err := decodeXML(resp, &x, "LIST UPLOADS", prefix); err != nil {
		return UploadPage{}, err
	}
	page := UploadPage{Truncated: x.IsTruncated, NextKeyMarker: x.NextKeyMarker, NextIDMarker: x.NextUploadIDMarker}
	for _, u := range x.Uploads {
		page.Uploads = append(page.Uploads, PendingUpload{Key: u.Key, ID: u.UploadID, Initiated: u.Initiated})
	}
	if page.Truncated && page.NextKeyMarker == "" && len(page.Uploads) > 0 {
		last := page.Uploads[len(page.Uploads)-1]
		page.NextKeyMarker, page.NextIDMarker = last.Key, last.ID
	}
	return page, nil
}

// ListObjects is ListObjectsV2 with start-after.
func (s *S3Store) ListObjects(ctx context.Context, prefix, after string) (ObjectPage, error) {
	q := url.Values{"list-type": {"2"}, "max-keys": {strconv.Itoa(listPartsPage)}}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if after != "" {
		q.Set("start-after", after)
	}
	resp, err := s.doQuery(ctx, http.MethodGet, "", q, nil, nil, 0)
	if err != nil {
		return ObjectPage{}, err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return ObjectPage{}, s3Error(resp, "LIST", prefix)
	}
	var x struct {
		IsTruncated bool `xml:"IsTruncated"`
		Contents    []struct {
			Key          string    `xml:"Key"`
			Size         int64     `xml:"Size"`
			LastModified time.Time `xml:"LastModified"`
		} `xml:"Contents"`
	}
	if err := decodeXML(resp, &x, "LIST", prefix); err != nil {
		return ObjectPage{}, err
	}
	page := ObjectPage{Truncated: x.IsTruncated}
	for _, c := range x.Contents {
		page.Objects = append(page.Objects, ObjectInfo{Key: c.Key, Size: c.Size, Modified: c.LastModified})
	}
	if page.Truncated && len(page.Objects) > 0 {
		page.Next = page.Objects[len(page.Objects)-1].Key
	}
	return page, nil
}
