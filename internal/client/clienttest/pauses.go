package clienttest

import (
	"net/http"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
)

// Write pauses (9.8, D47). A pause is kept per agent session, as humd
// does: every key issued for the same agent_session is covered, and the
// id of any of them lifts it. A key issued without a session is paused on
// its own. The fake's own key is a person key and is never paused.

type pauseRow struct {
	at, reason string
}

// pauseSubject is the subject a key's writes are paused under
// (core.WritePauseSubject, without the principal: the fake has one).
func pauseSubject(id string, k map[string]any) string {
	if k["kind"] == "session" {
		if s, _ := k["agent_session"].(string); s != "" {
			return "session:" + s
		}
	}
	return "key:" + id
}

// PauseKey pauses the writes of the subject an issued key belongs to, as
// humd does after a session was rate limited too often, and adds a
// session.paused event from app:humd. It reports whether the key exists.
// Pausing a subject that is already paused changes nothing.
func (s *Server) PauseKey(keyID, at, reason string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[keyID]
	if !ok {
		return false
	}
	if s.pauses == nil {
		s.pauses = map[string]pauseRow{}
	}
	subj := pauseSubject(keyID, k.body)
	if _, ok := s.pauses[subj]; ok {
		return true
	}
	s.pauses[subj] = pauseRow{at: at, reason: reason}
	s.events = append(s.events, map[string]any{"id": int64(len(s.events) + 1), "type": "session.paused", "schema": 1,
		"at": at, "actor": map[string]any{"principal": "app:humd"},
		"data": map[string]any{"key_id": keyID, "agent_session": k.body["agent_session"], "principal": k.body["principal"],
			"class": "write", "count": 10, "reason": reason}})
	return true
}

// keyJSON is an issued key as humd sends it: writes_paused_at and
// writes_paused_reason are always there, null while not paused.
func (s *Server) keyJSON(id string, k *issuedKey) map[string]any {
	out := make(map[string]any, len(k.body)+2)
	for f, v := range k.body {
		out[f] = v
	}
	out["writes_paused_at"], out["writes_paused_reason"] = nil, nil
	if p, ok := s.pauses[pauseSubject(id, k.body)]; ok {
		out["writes_paused_at"], out["writes_paused_reason"] = p.at, p.reason
	}
	return out
}

// resumeKey serves POST /keys/{id}/resume. The fake's own key may not
// resume itself (403), an unknown key is 404, a key that is not paused
// comes back unchanged; otherwise the pause is lifted and a
// session.resumed event is added.
func (s *Server) resumeKey(w http.ResponseWriter, path string) {
	id := strings.TrimSuffix(strings.TrimPrefix(path, "/keys/"), "/resume")
	if id == fakeKeyID {
		s.writeError(w, 403, apierr.OpForbidden, "a key cannot lift its own pause", []string{"hum key show"})
		return
	}
	k, ok := s.keys[id]
	if !ok {
		s.writeError(w, 404, apierr.NotFound, "no key "+id, []string{"hum key list"})
		return
	}
	subj := pauseSubject(id, k.body)
	if p, ok := s.pauses[subj]; ok {
		delete(s.pauses, subj)
		s.events = append(s.events, map[string]any{"id": int64(len(s.events) + 1), "type": "session.resumed", "schema": 1,
			"at": "2026-12-18T02:00:00Z", "actor": map[string]any{"principal": "user:tester", "key_id": fakeKeyID},
			"data": map[string]any{"key_id": id, "agent_session": k.body["agent_session"], "principal": k.body["principal"],
				"paused_at": p.at}})
	}
	writeJSON(w, 200, s.keyJSON(id, k))
}
