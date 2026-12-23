package clienttest

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
)

// Confidentiality levels (13.4, v0.2, D43) in the fake: the default level
// config (public 0, internal 1, restricted 2 with conceal), levels per
// directory prefix set with SetLevel, the caller's MaxLevel, GET /levels,
// GET /admin/reclassifications and the two policy events.

// Level ids of the default config (GET /levels).
const (
	LevelPublic     = 0
	LevelInternal   = 1
	LevelRestricted = 2 // conceal: unreadable paths look missing

	defaultLevel = LevelInternal
	highestLevel = LevelRestricted
)

var levelDefs = []map[string]any{
	{"id": LevelPublic, "name": "public", "conceal": false},
	{"id": LevelInternal, "name": "internal", "conceal": false},
	{"id": LevelRestricted, "name": "restricted", "conceal": true},
}

func concealed(level int) bool { return level == LevelRestricted }

// SetLevel gives every path under prefix (a directory ending with "/")
// level; the longest matching prefix wins, other paths are internal (1).
func (s *Server) SetLevel(prefix string, level int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.levels == nil {
		s.levels = map[string]int{}
	}
	s.levels[prefix] = level
}

// ReclassifyJob is one job GET /admin/reclassifications lists. Empty
// State is "pending"; empty CreatedAt is a fixed time.
type ReclassifyJob struct {
	JobID      string
	Prefix     string
	From, To   int
	SourceSeq  int64
	State      string
	Copied     int64
	Skipped    int64
	LastError  string
	CreatedAt  string
	FinishedAt string
}

// AddReclassifyJob adds a job; jobs are listed newest (last added) first.
func (s *Server) AddReclassifyJob(j ReclassifyJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reclass = append(s.reclass, j)
}

// PushEvent appends an event of type typ with data, as humd would after a
// policy merge (policy.changed) or a finished backfill (reclassify.done).
// It returns the event id.
func (s *Server) PushEvent(typ string, data map[string]any) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := int64(len(s.events) + 1)
	s.events = append(s.events, map[string]any{"id": id, "type": typ, "schema": 1,
		"at": "2026-12-18T00:00:00Z", "actor": map[string]any{"principal": "user:tester", "key_id": fakeKeyID},
		"data": data})
	return id
}

// eventTypes is the EventType enum of api/openapi.yaml.
var eventTypes = map[string]bool{"changeset.merged": true, "draft.conflict": true, "draft.created": true,
	"draft.revised": true, "draft.state_changed": true, "policy.changed": true, "reclassify.done": true,
	"retention.pruned": true, "session.paused": true, "session.resumed": true}

// levelOf is the level of a path or directory: the longest prefix set
// with SetLevel that contains it, else internal.
func (s *Server) levelOf(path string) int {
	best, level := -1, defaultLevel
	for p, l := range s.levels {
		if strings.HasPrefix(path, p) && len(p) > best {
			best, level = len(p), l
		}
	}
	return level
}

func (s *Server) canRead(path string) bool { return s.levelOf(path) <= s.MaxLevel }

// hidden reports whether path must look like it does not exist: its level
// is above the caller's and concealed.
func (s *Server) hidden(path string) bool {
	l := s.levelOf(path)
	return l > s.MaxLevel && concealed(l)
}

// levelForbidden writes 403 PATH_FORBIDDEN for a read above the caller's
// level on a level without conceal, with need_level and path_level.
func (s *Server) levelForbidden(w http.ResponseWriter, path, need string) {
	l := s.levelOf(path)
	s.writeErrorDetails(w, 403, apierr.PathForbidden, path+" is at level "+strconv.Itoa(l)+", above the key's max_level",
		[]string{"hum key show"}, map[string]any{"path": path, "need": need, "key_id": fakeKeyID,
			"key_paths": []string{"/hum/"}, "key_ops": s.ops(), "need_level": l, "path_level": l})
}

func (s *Server) listLevels(w http.ResponseWriter) {
	writeJSON(w, 200, map[string]any{"levels": levelDefs, "default": defaultLevel, "key_default": LevelInternal})
}

// issueMaxLevel checks max_level of POST /keys (raw: the JSON value or
// nil) and returns the level to store; ok false means an error was
// written.
func (s *Server) issueMaxLevel(w http.ResponseWriter, raw json.RawMessage) (int, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return min(s.MaxLevel, LevelInternal), true
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil || n < 0 || n > 32767 {
		s.writeError(w, 400, apierr.InvalidArgument, "max_level must be a level id (GET /levels)", nil)
		return 0, false
	}
	if n > highestLevel {
		s.writeError(w, 400, apierr.InvalidArgument, "max_level "+strconv.Itoa(n)+" is not a configured level", []string{"hum levels"})
		return 0, false
	}
	// The fake caller has no admin op, so the admin exception of POST /keys
	// (issue up to the highest level) does not apply.
	if n > s.MaxLevel {
		s.writeErrorDetails(w, 403, apierr.PathForbidden, "max_level is above the caller's", []string{"hum key show"},
			map[string]any{"need": "issue", "key_id": fakeKeyID, "key_paths": []string{"/hum/"}, "key_ops": s.ops(), "need_level": n})
		return 0, false
	}
	return n, true
}

// listReclassifications serves GET /admin/reclassifications: newest first,
// jobs on prefixes the caller cannot read left out; the cursor is an
// opaque position.
func (s *Server) listReclassifications(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix, state := q.Get("prefix"), q.Get("state")
	if prefix != "" && (!strings.HasPrefix(prefix, "/") || !strings.HasSuffix(prefix, "/")) {
		s.writeError(w, 400, apierr.InvalidArgument, "prefix must be a directory path", nil)
		return
	}
	switch state {
	case "", "pending", "running", "done", "superseded", "failed":
	default:
		s.writeError(w, 400, apierr.InvalidArgument, "unknown state "+state, nil)
		return
	}
	limit, ok := intQuery(q, "limit", 100)
	if !ok || limit < 1 || limit > 1000 {
		s.writeError(w, 400, apierr.InvalidArgument, "bad limit", nil)
		return
	}
	start := 0
	if c := q.Get("cursor"); c != "" {
		n, err := strconv.Atoi(strings.TrimPrefix(c, "rc"))
		if err != nil || !strings.HasPrefix(c, "rc") || n < 0 {
			s.writeError(w, 400, apierr.InvalidArgument, "bad cursor", nil)
			return
		}
		start = n
	}
	var all []ReclassifyJob
	for i := len(s.reclass) - 1; i >= 0; i-- {
		j := s.reclass[i]
		if j.State == "" {
			j.State = "pending"
		}
		if !strings.HasPrefix(j.Prefix, prefix) || (state != "" && j.State != state) || !s.canRead(j.Prefix) {
			continue
		}
		all = append(all, j)
	}
	jobs := []any{}
	var next any
	for i := start; i < len(all); i++ {
		if len(jobs) == int(limit) {
			next = "rc" + strconv.Itoa(i)
			break
		}
		jobs = append(jobs, reclassifyJSON(all[i]))
	}
	writeJSON(w, 200, map[string]any{"jobs": jobs, "next_cursor": next})
}

func reclassifyJSON(j ReclassifyJob) map[string]any {
	created := j.CreatedAt
	if created == "" {
		created = "2026-12-18T00:00:00Z"
	}
	return map[string]any{"job_id": j.JobID, "prefix": j.Prefix, "from": j.From, "to": j.To, "source_seq": j.SourceSeq,
		"state": j.State, "copied": j.Copied, "skipped": j.Skipped, "last_error": nullable(j.LastError),
		"created_at": created, "finished_at": nullable(j.FinishedAt)}
}

// visibleFiles drops changeset files the caller cannot read.
func (s *Server) visibleFiles(files []map[string]any) []map[string]any {
	out := []map[string]any{}
	for _, f := range files {
		if p, _ := f["path"].(string); s.canRead(p) {
			out = append(out, f)
		}
	}
	return out
}

// eventReadable reports whether the caller may see event e: at least one
// of its paths or prefixes is at or below its level (D38).
func (s *Server) eventReadable(e map[string]any) bool {
	paths := eventPaths(e)
	if len(paths) == 0 {
		return true
	}
	for _, p := range paths {
		if s.canRead(p) {
			return true
		}
	}
	return false
}
