package clienttest

import (
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
)

// What hum follow needs from the fake: file modes per version (exec and
// symlink, and chmod entries in GET /diff), merges made without a draft,
// paged GET /tree, signed downloads of large files, and events that get
// cleaned up under a stale cursor.

// CursorExpired is the code the fake sends, with HTTP 410, when GET /events
// is asked for events after a cursor that cleanup has passed. The contract
// has no code for it yet (proposal #180, section 8), so clients key on the
// status.
const CursorExpired apierr.Code = "CURSOR_EXPIRED"

// Commit changes main as one merged changeset, as if a draft had merged:
// files maps a path to its new content, nil deleting it; modes sets the mode
// ("file", "exec" or "symlink", the content of a symlink being its target)
// of a path, also on its own for a mode-only change. It records the
// changeset.merged event and returns the new seq; with no net change it
// returns the head and records nothing.
func (s *Server) Commit(files map[string]*string, modes map[string]string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, prevModes := copyFiles(s.main), copyFiles(s.modes)
	for p, c := range files {
		if c == nil {
			delete(s.main, p)
			delete(s.modes, p)
			continue
		}
		s.main[p] = *c
	}
	for p, m := range modes {
		if m == "file" || m == "" {
			delete(s.modes, p)
		} else if _, ok := s.main[p]; ok {
			s.modes[p] = m
		}
	}
	changed := diffWithModes(prev, s.main, prevModes, s.modes, "/")
	if len(changed) == 0 {
		return s.seq
	}
	s.seq++
	s.versions[s.seq] = copyFiles(s.main)
	s.snapshotModes()
	s.csets[s.seq] = changeset{seq: s.seq, message: "commit", files: changed}
	paths := []any{}
	for _, f := range changed {
		paths = append(paths, f["path"])
	}
	s.events = append(s.events, map[string]any{"id": int64(len(s.events) + 1), "type": "changeset.merged", "schema": 1,
		"at": "2026-12-18T00:00:00Z", "actor": map[string]any{"principal": "user:tester", "key_id": fakeKeyID},
		"data": map[string]any{"ref": "main", "seq": s.seq, "paths": paths}})
	return s.seq
}

// Str returns a pointer to s, for Commit.
func Str(s string) *string { return &s }

// ExpireEvents makes events up to and including id count as cleaned up: a
// GET /events with 0 < after < id answers 410 CURSOR_EXPIRED. after=0 still
// starts from the oldest event kept.
func (s *Server) ExpireEvents(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eventFloor = id
}

// LastEventID returns the id of the newest event.
func (s *Server) LastEventID() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.events))
}

// FailDownloads makes the next n downloads of signed URLs answer 403, as an
// expired URL does.
func (s *Server) FailDownloads(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failObjects += n
}

// FailFile makes batch reads of path answer the per-file error code (as a
// file whose content was reclaimed answers VERSION_PRUNED) until
// FailFile(path, "") clears it.
func (s *Server) FailFile(path string, code apierr.Code) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fileErrors == nil {
		s.fileErrors = map[string]apierr.Code{}
	}
	if code == "" {
		delete(s.fileErrors, path)
		return
	}
	s.fileErrors[path] = code
}

// snapshotModes records the modes of main as those of version s.seq.
func (s *Server) snapshotModes() {
	m := map[string]string{}
	for p, mode := range s.modes {
		if _, ok := s.main[p]; ok {
			m[p] = mode
		} else {
			delete(s.modes, p)
		}
	}
	s.modeVers[s.seq] = m
}

// modeAt is the mode of path at ref ("", "main", "main@N" or a draft,
// which keeps the modes of its base).
func (s *Server) modeAt(ref, path string) string {
	modes := s.modes
	switch {
	case strings.HasPrefix(ref, "main@"):
		n, _ := strconv.ParseInt(strings.TrimPrefix(ref, "main@"), 10, 64)
		modes = s.modeVers[n]
	case strings.HasPrefix(ref, "draft/"):
		id, _, _ := strings.Cut(strings.TrimPrefix(ref, "draft/"), "@")
		if d, ok := s.drafts[id]; ok {
			modes = s.modeVers[d.baseSeq]
		}
	}
	if m, ok := modes[path]; ok {
		return m
	}
	return "file"
}

func (s *Server) modesOf(ref string) map[string]string {
	switch {
	case strings.HasPrefix(ref, "main@"):
		n, _ := strconv.ParseInt(strings.TrimPrefix(ref, "main@"), 10, 64)
		return s.modeVers[n]
	case strings.HasPrefix(ref, "draft/"):
		id, _, _ := strings.Cut(strings.TrimPrefix(ref, "draft/"), "@")
		if d, ok := s.drafts[id]; ok {
			return s.modeVers[d.baseSeq]
		}
	}
	return s.modes
}

// withMode fills in the mode of a FileResult read at ref and, past
// InlineLimit, swaps the content for a signed download_url.
func (s *Server) withMode(ref string, fr map[string]any) map[string]any {
	if fr["exists"] != true {
		return fr
	}
	p := fr["path"].(string)
	fr["mode"] = s.modeAt(ref, p)
	if c, ok := fr["content"].(string); ok && s.InlineLimit > 0 && len(c) > s.InlineLimit {
		name := strings.TrimPrefix(Blob(c), "sha256:")
		s.objects[name] = c
		delete(fr, "content")
		fr["download_url"] = s.URL + "/_objects/" + name + "?sig=test"
	}
	return fr
}

// serveObject serves GET /_objects/<name>, the fake's signed URLs.
func (s *Server) serveObject(w http.ResponseWriter, r *http.Request) {
	if s.failObjects > 0 {
		s.failObjects--
		s.writeError(w, 403, apierr.PathForbidden, "signed URL expired", nil)
		return
	}
	c, ok := s.objects[strings.TrimPrefix(r.URL.Path, "/_objects/")]
	if !ok || r.Method != http.MethodGet {
		s.writeError(w, 404, apierr.NotFound, "no object", nil)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write([]byte(c))
}

// diffModes is diffViews with the modes of both versions: old_mode and
// new_mode as stored, and "chmod" entries for mode-only changes.
func (s *Server) diffModes(fromRef, toRef string, from, to map[string]string, prefix string) []map[string]any {
	return diffWithModes(from, to, s.modesOf(fromRef), s.modesOf(toRef), prefix)
}

func diffWithModes(from, to, fromModes, toModes map[string]string, prefix string) []map[string]any {
	mode := func(view, modes map[string]string, p string) any {
		if _, ok := view[p]; !ok {
			return nil
		}
		if m, ok := modes[p]; ok {
			return m
		}
		return "file"
	}
	entries := diffViews(from, to, prefix)
	seen := map[string]bool{}
	for _, e := range entries {
		p := e["path"].(string)
		seen[p] = true
		e["old_mode"], e["new_mode"] = mode(from, fromModes, p), mode(to, toModes, p)
	}
	for p, c := range to {
		if seen[p] || !strings.HasPrefix(p, prefix) {
			continue
		}
		if old, ok := from[p]; !ok || old != c {
			continue
		}
		om, nm := mode(from, fromModes, p), mode(to, toModes, p)
		if om != nm {
			entries = append(entries, map[string]any{"path": p, "op": "chmod",
				"old_blob": Blob(c), "new_blob": Blob(c), "old_mode": om, "new_mode": nm})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i]["path"].(string) < entries[j]["path"].(string) })
	return entries
}

// pageNames applies GET /tree's cursor and limit to sorted names. The
// fake's cursor is the last name of the previous page.
func pageNames(names []string, cursor, limitText string) ([]string, any) {
	if cursor != "" {
		i := sort.SearchStrings(names, cursor)
		for i < len(names) && names[i] <= cursor {
			i++
		}
		names = names[i:]
	}
	limit, err := strconv.Atoi(limitText)
	if err != nil || limit <= 0 {
		return names, nil
	}
	if len(names) > limit {
		return names[:limit], names[limit-1]
	}
	return names, nil
}
