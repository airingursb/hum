package clienttest

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
)

// Hard delete (13.9): POST /admin/purge:preview and POST /admin/purge.
// The fake keeps no content index: a path target purges a made-up hash
// derived from the path, a blob target that blob. PurgeBlocked makes both
// report the content at the head of main.

// PurgeBlocked lists paths the fake reports at the head of main for every
// purge target (CONTENT_IN_USE on POST /admin/purge).
func (s *Server) SetPurgeBlocked(paths ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeBlocked = paths
}

func (s *Server) purgeRoute(w http.ResponseWriter, path string, body []byte) {
	var req struct {
		Blob   *string `json:"blob"`
		Path   *string `json:"path"`
		Ref    *string `json:"ref"`
		Reason *string `json:"reason"`
	}
	if err := json.Unmarshal(body, &req); err != nil || (req.Blob == nil) == (req.Path == nil) {
		s.writeError(w, 400, apierr.InvalidArgument, "give exactly one of blob and path", nil)
		return
	}
	blob := ""
	if req.Blob != nil {
		blob = *req.Blob
	} else {
		blob = "sha256:" + strings.Repeat("ab", 32)
	}
	if s.purged == nil {
		s.purged = map[string]map[string]any{}
	}
	plan := map[string]any{"blob": blob, "size": 12, "git_sha1": strings.Repeat("0", 40), "is_text": true, "levels": []int{1},
		"purged": s.purged[blob], "blocked": nonNilStrings(s.purgeBlocked), "versions": []any{}, "drafts": []any{}, "git_commits": []any{},
		"uploads": 0, "bundles": []string{}, "truncated": false}
	if path == "/admin/purge:preview" {
		writeJSON(w, 200, plan)
		return
	}
	if req.Reason == nil || *req.Reason == "" {
		s.writeError(w, 400, apierr.InvalidArgument, "reason is required", nil)
		return
	}
	if len(s.purgeBlocked) > 0 {
		s.writeErrorDetails(w, 409, apierr.ContentInUse, blob+" is still at the head of main", nil,
			map[string]any{"blob": blob, "paths": s.purgeBlocked, "truncated": false})
		return
	}
	already := s.purged[blob] != nil
	if !already {
		s.purges++
		s.purged[blob] = map[string]any{"record": int64(1000 + s.purges), "blob": blob, "size": 12, "git_sha1": strings.Repeat("0", 40),
			"purged_at": time.Now().UTC().Format(time.RFC3339), "principal": "user:test", "key_id": nil, "reason": *req.Reason,
			"done": true, "done_at": time.Now().UTC().Format(time.RFC3339)}
	}
	out := map[string]any{}
	for k, v := range s.purged[blob] {
		out[k] = v
	}
	out["already"], out["plan"], out["deleted"] = already, plan, map[string]any{"objects": 2, "versions": 0, "bundles": []string{}}
	writeJSON(w, 200, out)
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
