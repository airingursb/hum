package clienttest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/airingursb/hum/internal/apierr"
)

// commit is POST /commit (D45) made of the fake's own open, changes and
// merge: a temporary draft that is abandoned when the write fails, and
// draft_state on a conflict.
func (s *Server) commit(w http.ResponseWriter, body []byte) {
	var req struct {
		Base       string           `json:"base"`
		Message    string           `json:"message"`
		OnConflict string           `json:"on_conflict"`
		Changes    []map[string]any `json:"changes"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Message == "" || len(req.Changes) == 0 {
		s.writeError(w, 400, apierr.InvalidArgument, "message and changes are required", nil)
		return
	}
	paths := make([]string, 0, len(req.Changes))
	for _, ch := range req.Changes {
		if nb, _ := ch["new_blob"].(string); nb != "" && ch["content_b64"] == nil {
			s.writeError(w, 422, apierr.BlobMissing, "POST /commit takes inline content or copy_from only", nil)
			return
		}
		p, _ := ch["path"].(string)
		paths = append(paths, p)
	}
	if !s.CanMerge {
		s.writeError(w, 403, apierr.MergeNotAllowed, "key has no merge", nil)
		return
	}
	step := func(f func(http.ResponseWriter, []byte), b any) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		raw, _ := json.Marshal(b)
		f(rec, raw)
		return rec
	}
	pass := func(rec *httptest.ResponseRecorder) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}
	rec := step(s.openDraft, map[string]any{"title": req.Message, "paths": paths, "base": req.Base})
	if rec.Code != 201 {
		pass(rec)
		return
	}
	var opened struct {
		DraftID string `json:"draft_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &opened)
	d := s.drafts[opened.DraftID]
	d.kind = "commit"
	rec = step(func(w http.ResponseWriter, b []byte) { s.changes(w, d, b) },
		map[string]any{"expected_rev": 0, "message": req.Message, "changes": req.Changes})
	if rec.Code != 200 {
		d.state, d.closed = "abandoned", "2026-12-18T02:00:00Z"
		pass(rec)
		return
	}
	rec = step(func(w http.ResponseWriter, b []byte) { s.merge(w, d, b) }, map[string]any{"rev": d.rev})
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	switch {
	case rec.Code == 200:
		out["draft_id"] = d.id
		writeJSON(w, 200, out)
	case rec.Code == 409 && d.state == "conflicted":
		e := out["error"].(map[string]any)
		det := e["details"].(map[string]any)
		det["draft_state"] = "conflicted"
		if req.OnConflict == "abandon" {
			d.state, d.closed = "abandoned", "2026-12-18T02:00:00Z"
			det["draft_state"], e["next"] = "abandoned", []any{"hum draft restore " + d.id}
		}
		writeJSON(w, 409, out)
	default:
		d.state, d.closed = "abandoned", "2026-12-18T02:00:00Z"
		pass(rec)
	}
}
