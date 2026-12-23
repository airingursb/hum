package clienttest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/apierr"
)

// The prune job's surface (6.13, D42): GET /admin/retention, POST
// /admin/retention:hold and :release, and what reads look like once some
// versions of a path were pruned (PruneHistory).

// MaxHold is HUM_RETENTION_MAX_HOLD of the fake: how far ahead a hold may
// end.
const MaxHold = 30 * 24 * time.Hour

type retentionHold struct {
	until  time.Time
	reason string
}

// prunedRange is one pruned_ranges row of a path: main@from up to, not
// including, main@to.
type prunedRange struct {
	from, to int64
}

// SetRetentionEnabled sets what GET /admin/retention reports as enabled
// (the deployment's HUM_RETENTION).
func (s *Server) SetRetentionEnabled(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retentionOn = on
}

// PruneHistory marks the versions of path from main@from up to, not
// including, main@to as pruned, as one prune batch would: GET /history folds
// its changes in that range into one "pruned" entry (unless expand=true),
// GET /files at a version in it answers 410 VERSION_PRUNED, GET
// /admin/retention counts it, and GET /events gets a retention.pruned event
// from app:humd.
func (s *Server) PruneHistory(path string, from, to int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pruned == nil {
		s.pruned = map[string][]prunedRange{}
	}
	r := prunedRange{from: from, to: to}
	s.pruned[path] = append(s.pruned[path], r)
	repo := "/"
	if parts := strings.SplitN(path, "/", 3); len(parts) == 3 {
		repo = "/" + parts[1] + "/"
	}
	s.events = append(s.events, map[string]any{"id": int64(len(s.events) + 1), "type": "retention.pruned", "schema": 1,
		"at": "2026-12-18T00:00:00Z", "actor": map[string]any{"principal": "app:humd"},
		"data": map[string]any{"repo": repo, "rule_set_seq": 1, "path_count": 1, "version_count": s.changesIn(path, r),
			"bytes": 0, "from_seq": from, "to_seq": to, "files": []string{path}, "files_truncated": false}})
}

// HoldUntil returns the end of repo's hold, zero when it has none.
func (s *Server) HoldUntil(repo string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holds[repo].until
}

// prunedAt returns the range of path that covers main@seq.
func (s *Server) prunedAt(path string, seq int64) (prunedRange, bool) {
	for _, r := range s.pruned[path] {
		if seq >= r.from && seq < r.to {
			return r, true
		}
	}
	return prunedRange{}, false
}

// changesIn counts the changesets in [r.from, r.to) that touched path.
func (s *Server) changesIn(path string, r prunedRange) int {
	n := 0
	for seq := r.from; seq < r.to; seq++ {
		for _, f := range s.csets[seq].files {
			if f["path"] == path {
				n++
			}
		}
	}
	return n
}

func (r prunedRange) json(changes int) map[string]any {
	return map[string]any{"from": fmt.Sprintf("main@%d", r.from), "to": fmt.Sprintf("main@%d", r.to), "changes": changes,
		"first_at": "2026-12-18T00:00:00Z", "last_at": "2026-12-18T00:00:00Z"}
}

// oldestKept is the first version of path on main after its pruned ranges.
func (s *Server) oldestKept(path string) int64 {
	var kept int64 = 1
	for _, r := range s.pruned[path] {
		if r.from <= kept && r.to > kept {
			kept = r.to
		}
	}
	return kept
}

// prunedRead answers GET /files at a pruned version of path with 410, and
// reports whether it did.
func (s *Server) prunedRead(w http.ResponseWriter, path, ref string) bool {
	n, ok := strings.CutPrefix(ref, "main@")
	if !ok {
		return false
	}
	seq, err := strconv.ParseInt(n, 10, 64)
	if err != nil {
		return false
	}
	r, ok := s.prunedAt(path, seq)
	if !ok {
		return false
	}
	kept := fmt.Sprintf("main@%d", s.oldestKept(path))
	s.writeErrorDetails(w, 410, apierr.VersionPruned, path+" at "+ref+" was pruned by retention",
		[]string{"hum cat " + path + " --ref " + kept, "hum log " + path},
		map[string]any{"path": path, "version": ref, "pruned": r.json(s.changesIn(path, r)), "oldest_kept": kept,
			"rule": map[string]any{"repo": "/hum/", "pattern": "**", "keep_versions": 1, "keep_days": nil}})
	return true
}

// foldPruned replaces the history entries of path inside a pruned range by
// one "pruned" entry, at the place of the newest of them (8.6).
func (s *Server) foldPruned(path string, entries []any) []any {
	out := make([]any, 0, len(entries))
	done := map[prunedRange]bool{}
	for _, e := range entries {
		seq := e.(map[string]any)["seq"].(int64)
		r, ok := s.prunedAt(path, seq)
		if !ok {
			out = append(out, e)
			continue
		}
		if done[r] {
			continue
		}
		done[r] = true
		out = append(out, map[string]any{"kind": "pruned", "ref": "main", "pruned": r.json(s.changesIn(path, r))})
	}
	return out
}

func (s *Server) retentionRepo(w http.ResponseWriter, name string) bool {
	if !repoNameRE.MatchString(name) {
		s.writeError(w, 400, apierr.InvalidArgument, "repo must match [a-z0-9][a-z0-9._-]{0,62}", nil)
		return false
	}
	if _, ok := s.repos[name]; !ok {
		s.writeError(w, 404, apierr.NotFound, "no repo "+name, []string{"hum repo list"})
		return false
	}
	return true
}

// retentionStatus is the RetentionStatus of repo at now.
func (s *Server) retentionStatus(repo string, now time.Time) map[string]any {
	st := map[string]any{"repo": "/" + repo + "/", "enabled": s.retentionOn, "hold_until": nil, "hold_reason": nil,
		"reclaim_held": false, "last_seq": 0, "queue_due": 0, "queue_total": 0, "pruned_ranges": 0, "pruned_changes": 0,
		"reclaim_pending": 0, "reclaim_pending_bytes": 0, "reclaimed": 0}
	if s.retentionOn {
		st["last_seq"] = s.seq
	}
	if h, ok := s.holds[repo]; ok && h.until.After(now) {
		st["hold_until"] = h.until.UTC().Format(time.RFC3339)
		if h.reason != "" {
			st["hold_reason"] = h.reason
		}
	}
	for _, h := range s.holds {
		if h.until.After(now) {
			st["reclaim_held"] = true
		}
	}
	var ranges, changes int
	for path, rs := range s.pruned {
		if !strings.HasPrefix(path, "/"+repo+"/") {
			continue
		}
		for _, r := range rs {
			ranges++
			changes += s.changesIn(path, r)
		}
	}
	st["pruned_ranges"], st["pruned_changes"] = ranges, changes
	return st
}

// retentionAdmin serves GET /admin/retention and POST :hold and :release.
func (s *Server) retentionAdmin(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	now := time.Now()
	if s.holds == nil {
		s.holds = map[string]retentionHold{}
	}
	if r.Method == http.MethodGet {
		repo := r.URL.Query().Get("repo")
		if repo == "" {
			s.writeError(w, 400, apierr.InvalidArgument, "query parameter repo is required", nil)
			return
		}
		if s.retentionRepo(w, repo) {
			writeJSON(w, 200, s.retentionStatus(repo, now))
		}
		return
	}
	var req struct {
		Repo   *string `json:"repo"`
		Until  *string `json:"until"`
		Reason string  `json:"reason"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Repo == nil {
		s.writeError(w, 400, apierr.InvalidArgument, "repo is required", nil)
		return
	}
	if !s.retentionRepo(w, *req.Repo) {
		return
	}
	if path == "/admin/retention:release" {
		delete(s.holds, *req.Repo)
		writeJSON(w, 200, s.retentionStatus(*req.Repo, now))
		return
	}
	if req.Until == nil {
		s.writeError(w, 400, apierr.InvalidArgument, "until is required", nil)
		return
	}
	until, err := time.Parse(time.RFC3339, *req.Until)
	switch {
	case err != nil:
		s.writeError(w, 400, apierr.InvalidArgument, "until must be an RFC 3339 date-time", nil)
	case !until.After(now):
		s.writeError(w, 400, apierr.InvalidArgument, "until must be later than now", nil)
	case until.After(now.Add(MaxHold)):
		s.writeError(w, 400, apierr.InvalidArgument, "until is more than HUM_RETENTION_MAX_HOLD (30 days) ahead", nil)
	case utf8.RuneCountInString(req.Reason) > 500:
		s.writeError(w, 400, apierr.InvalidArgument, "reason is longer than 500 characters", nil)
	default:
		s.holds[*req.Repo] = retentionHold{until: until, reason: req.Reason}
		writeJSON(w, 200, s.retentionStatus(*req.Repo, now))
	}
}
