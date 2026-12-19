package clienttest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
)

// maxUpload is the PUT limit of v0.1 (openapi uploadContent).
const maxUpload = 100 << 20

// Staged returns the contents uploaded to a draft's staging area, by blob.
func (s *Server) Staged(draftID string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return copyFiles(s.staged[draftID])
}

// BlobRule says which content a draft may name by new_blob, and what
// uploads:check answers about it.
type BlobRule int

const (
	// BlobsOwnDraft, the default: content is available to a draft only
	// when it was uploaded to that draft or is written in it, for
	// uploads:check and changes alike (openapi Change.new_blob, "uploaded
	// to this draft"; the fix #94 asks for).
	BlobsOwnDraft BlobRule = iota
	// BlobsArchived emulates humd before #94: content on main (the fake's
	// stand-in for archived) is available to every draft, for
	// uploads:check and changes alike.
	BlobsArchived
	// BlobsCheckArchived is #94 fixed in changes only: uploads:check still
	// says content on main need not be uploaded (D12: check answers
	// truthfully in v0.1), but changes refuse it with BLOB_MISSING unless
	// this draft has it.
	BlobsCheckArchived
)

// SetBlobRule sets which content counts as available to a draft.
func (s *Server) SetBlobRule(r BlobRule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blobRule = r
}

// blobContent finds content by hash that draft d may name by new_blob:
// uploaded to d or written in d's view, and under BlobsArchived also on
// main. forCheck is true for uploads:check, which BlobsCheckArchived
// answers as BlobsArchived does.
func (s *Server) blobContent(d *draft, blob string, forCheck bool) (string, bool) {
	if c, ok := s.staged[d.id][blob]; ok {
		return c, true
	}
	for _, c := range d.files {
		if Blob(c) == blob {
			return c, true
		}
	}
	if s.blobRule == BlobsArchived || (forCheck && s.blobRule == BlobsCheckArchived) {
		for _, c := range s.main {
			if Blob(c) == blob {
				return c, true
			}
		}
	}
	return "", false
}

// checkUploads: POST /drafts/{id}/uploads:check.
func (s *Server) checkUploads(w http.ResponseWriter, d *draft, body []byte) {
	var req struct {
		Items []struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
			Size   *int64 `json:"size"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Items) == 0 {
		s.writeError(w, 400, apierr.InvalidArgument, "items are required", nil)
		return
	}
	items := []any{}
	for _, it := range req.Items {
		if it.Path == "" || !strings.HasPrefix(it.SHA256, "sha256:") || it.Size == nil {
			s.writeError(w, 400, apierr.InvalidArgument, "each item needs path, sha256 and size", nil)
			return
		}
		if !strings.HasPrefix(it.Path, "/hum/") {
			s.writeError(w, 403, apierr.PathForbidden, "key cannot write "+it.Path, nil)
			return
		}
		_, have := s.blobContent(d, it.SHA256, true)
		items = append(items, map[string]any{"path": it.Path, "sha256": it.SHA256, "need": !have})
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// upload: PUT /drafts/{id}/uploads/{sha256}.
func (s *Server) upload(w http.ResponseWriter, r *http.Request, d *draft, rawHash string, body []byte) {
	h, err := url.PathUnescape(rawHash)
	if err != nil {
		s.writeError(w, 400, apierr.InvalidArgument, "bad sha256 in the path", nil)
		return
	}
	if !strings.HasPrefix(h, "sha256:") {
		h = "sha256:" + h
	}
	if r.ContentLength < 0 {
		s.writeError(w, 400, apierr.InvalidArgument, "Content-Length is required", nil)
		return
	}
	if r.ContentLength > maxUpload {
		s.writeError(w, 413, apierr.TooLarge, "uploads are at most 100 MB in v0.1", nil)
		return
	}
	if !d.live() {
		s.writeError(w, 409, apierr.DraftClosed, "draft is "+d.state, nil)
		return
	}
	if got := Blob(string(body)); got != h || int64(len(body)) != r.ContentLength {
		s.writeErrorDetails(w, 422, apierr.HashMismatch, "uploaded content does not match its sha256 or size", nil,
			map[string]any{"declared": h, "actual": got, "size": len(body)})
		return
	}
	status := 201
	if _, ok := s.staged[d.id][h]; ok {
		status = 200
	} else {
		if s.staged[d.id] == nil {
			s.staged[d.id] = map[string]string{}
		}
		s.staged[d.id][h] = string(body)
	}
	writeJSON(w, status, map[string]any{"upload_id": fmt.Sprintf("u_01JFR2K9Q8AB3CD4EF5GH6JK%02d", len(s.staged[d.id])),
		"sha256": h, "size": len(body), "is_text": false, "state": "verified"})
}
