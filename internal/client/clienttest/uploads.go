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

// blobContent finds content by hash: uploaded to this draft, or on main
// (the fake's stand-in for "archived").
func (s *Server) blobContent(d *draft, blob string) (string, bool) {
	if c, ok := s.staged[d.id][blob]; ok {
		return c, true
	}
	for _, c := range s.main {
		if Blob(c) == blob {
			return c, true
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
		_, have := s.blobContent(d, it.SHA256)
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
