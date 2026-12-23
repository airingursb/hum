package clienttest

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
)

// auditRecord is one row of the fake's operation log. Hash covers the
// fields below it the way 13.7 chains them, so editing a field without
// rehashing is what a manual database edit looks like.
type auditRecord struct {
	id        int64
	at        string
	principal string
	keyID     string
	action    string
	target    string
	result    string
	errorCode string
	idemKey   string
	prevHash  string
	hash      string
}

func (e *auditRecord) text() string {
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	return strings.Join([]string{"hum-audit-v1", strconv.FormatInt(e.id, 10), e.at, e.principal, dash(e.keyID),
		"-", "-", e.action, e.target, e.result, dash(e.errorCode), dash(e.idemKey)}, "\n")
}

func chainHash(prev, text string) string {
	h := sha256.Sum256([]byte(prev + "\n" + text))
	return "sha256:" + fmt.Sprintf("%x", h[:])
}

var zeroHash = "sha256:" + strings.Repeat("0", 64)

// issuedKey is a key issued through POST /keys.
type issuedKey struct {
	body    map[string]any
	revoked bool
}

const fakeKeyID = "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C"

// TamperAudit changes the target of audit record id without fixing its
// hash, as someone editing audit_log by hand would. It reports whether the
// record exists.
func (s *Server) TamperAudit(id int64, target string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.audit {
		if s.audit[i].id == id {
			s.audit[i].target = target
			return true
		}
	}
	return false
}

// AuditLen returns the number of audit records.
func (s *Server) AuditLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.audit)
}

// auditAction names the audit action of a write route, "" for none.
func auditAction(method, path string) string {
	switch {
	case method == http.MethodPost && path == "/drafts":
		return "draft.create"
	case method == http.MethodPost && strings.HasPrefix(path, "/drafts/"):
		_, action, _ := strings.Cut(strings.TrimPrefix(path, "/drafts/"), "/")
		return "draft." + action
	case method == http.MethodPost && path == "/keys":
		return "key.issue"
	case method == http.MethodPost && strings.HasPrefix(path, "/keys/") && strings.HasSuffix(path, "/resume"):
		return "key.resume"
	case method == http.MethodDelete && strings.HasPrefix(path, "/keys/"):
		return "key.revoke"
	}
	return ""
}

// recordAudit appends one record for a write that was handled (not
// replayed), denied ones included (13.6).
func (s *Server) recordAudit(method, path, idemKey string, status int, body []byte) {
	action := auditAction(method, path)
	if action == "" {
		return
	}
	var resp struct {
		DraftID string `json:"draft_id"`
		Key     struct {
			KeyID string `json:"key_id"`
		} `json:"key"`
		KeyID string `json:"key_id"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &resp)
	var target string
	switch {
	case strings.HasPrefix(path, "/drafts/"):
		id, _, _ := strings.Cut(strings.TrimPrefix(path, "/drafts/"), "/")
		target = "draft/" + id
	case path == "/drafts":
		target = "draft/" + resp.DraftID
	case path == "/keys":
		target = "key/" + resp.Key.KeyID
	default:
		target = "key/" + strings.TrimSuffix(strings.TrimPrefix(path, "/keys/"), "/resume")
	}
	result, code := "ok", ""
	if status >= 400 {
		result, code = "denied", resp.Error.Code
	}
	prev := zeroHash
	if n := len(s.audit); n > 0 {
		prev = s.audit[n-1].hash
	}
	e := auditRecord{id: int64(len(s.audit) + 1), at: fmt.Sprintf("2026-12-18T00:00:%02dZ", len(s.audit)%60),
		principal: "user:tester", keyID: fakeKeyID, action: action, target: target, result: result,
		errorCode: code, idemKey: idemKey, prevHash: prev}
	e.hash = chainHash(prev, e.text())
	s.audit = append(s.audit, e)
	s.auditHead = e.hash
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (e *auditRecord) json() map[string]any {
	return map[string]any{"id": e.id, "at": e.at, "principal": e.principal, "key_id": nullStr(e.keyID),
		"on_behalf_of": nil, "agent_session": nil, "action": e.action, "target": e.target, "result": e.result,
		"error_code": nullStr(e.errorCode), "idem_key": nullStr(e.idemKey), "detail": nil,
		"prev_hash": e.prevHash, "hash": e.hash}
}

func intQuery(q url.Values, name string, def int64) (int64, bool) {
	v := q.Get(name)
	if v == "" {
		return def, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil && n >= 0
}

// listAudit serves GET /audit.
func (s *Server) listAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, ok1 := intQuery(q, "after", 0)
	limit, ok2 := intQuery(q, "limit", 100)
	if !ok1 || !ok2 || limit < 1 || limit > 1000 {
		s.writeError(w, 400, apierr.InvalidArgument, "bad after or limit", nil)
		return
	}
	entries := []any{}
	var next any
	for i := range s.audit {
		e := &s.audit[i]
		if e.id <= after || (q.Get("principal") != "" && e.principal != q.Get("principal")) ||
			(q.Get("action") != "" && e.action != q.Get("action")) {
			continue
		}
		if int64(len(entries)) == limit {
			next = entries[len(entries)-1].(map[string]any)["id"]
			break
		}
		entries = append(entries, e.json())
	}
	writeJSON(w, 200, map[string]any{"entries": entries, "next_after": next})
}

// verifyAudit serves POST /audit:verify the way 13.7 describes: gap,
// chain_broken, content_changed per record, then head_mismatch. It has one
// line, main, which it always reports intact.
func (s *Server) verifyAudit(w http.ResponseWriter, body []byte) {
	var req struct {
		AuditOnly bool  `json:"audit_only"`
		FromID    int64 `json:"from_id"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil || req.FromID < 0 {
			s.writeError(w, 400, apierr.InvalidArgument, "bad verify request", nil)
			return
		}
	}
	from := req.FromID
	if from < 1 {
		from = 1
	}
	var checked int64
	fail := func(e *auditRecord, problem string) {
		writeJSON(w, 200, map[string]any{"ok": false, "audit_checked": checked,
			"first_failure": map[string]any{"chain": "audit", "id": e.id, "at": e.at, "action": e.action, "problem": problem}})
	}
	var prev *auditRecord
	for i := range s.audit {
		e := &s.audit[i]
		if e.id < from {
			continue
		}
		switch {
		case prev == nil && e.id != from, prev != nil && e.id != prev.id+1:
			fail(e, "gap")
			return
		case prev == nil && from == 1 && e.prevHash != zeroHash, prev != nil && e.prevHash != prev.hash:
			fail(e, "chain_broken")
			return
		case chainHash(e.prevHash, e.text()) != e.hash:
			fail(e, "content_changed")
			return
		}
		checked++
		prev = e
	}
	if prev != nil && prev.hash != s.auditHead {
		fail(prev, "head_mismatch")
		return
	}
	rep := map[string]any{"ok": true, "audit_checked": checked, "first_failure": nil}
	if !req.AuditOnly {
		rep["lines"] = []any{map[string]any{"ref": "main", "checked": s.seq, "ok": true}}
	}
	writeJSON(w, 200, rep)
}

// refs serves GET /refs: main only.
func (s *Server) refs(w http.ResponseWriter) {
	writeJSON(w, 200, map[string]any{"refs": []any{map[string]any{"name": "main", "kind": "main",
		"head_seq": s.seq, "head_hash": Blob(fmt.Sprintf("changeset %d", s.seq)), "frozen": false,
		"frozen_reason": nil, "created_at": "2026-12-18T00:00:00Z"}}})
}

func (s *Server) callerKey() map[string]any {
	return map[string]any{"key_id": fakeKeyID, "kind": "person",
		"principal": "user:tester", "paths": []string{"/hum/"}, "ops": s.ops(), "can_merge": s.CanMerge,
		"max_level": s.MaxLevel, "writes_paused_at": nil, "writes_paused_reason": nil,
		"created_at": "2026-12-18T00:00:00Z"}
}

// issueKey serves POST /keys: paths under /hum/, ops a subset of the
// caller's.
func (s *Server) issueKey(w http.ResponseWriter, body []byte) {
	var req struct {
		Name         string          `json:"name"`
		Kind         string          `json:"kind"`
		Paths        []string        `json:"paths"`
		Ops          []string        `json:"ops"`
		ExpiresIn    int64           `json:"expires_in"`
		AgentSession string          `json:"agent_session"`
		Ticket       string          `json:"ticket"`
		MaxLevel     json.RawMessage `json:"max_level"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Kind == "" || len(req.Paths) == 0 || len(req.Ops) == 0 {
		s.writeError(w, 400, apierr.InvalidArgument, "kind, paths and ops are required", nil)
		return
	}
	maxLevel, ok := s.issueMaxLevel(w, req.MaxLevel)
	if !ok {
		return
	}
	if req.Kind == "session" && (req.AgentSession == "" || req.ExpiresIn == 0) {
		s.writeError(w, 400, apierr.InvalidArgument, "session keys need agent_session and expires_in", nil)
		return
	}
	for _, p := range req.Paths {
		if !strings.HasPrefix(p, "/hum/") {
			s.writeErrorDetails(w, 403, apierr.PathForbidden, p+" is outside the caller's paths",
				[]string{"hum key show"}, map[string]any{"paths": []string{p}})
			return
		}
	}
	have := map[string]bool{}
	for _, o := range s.ops() {
		have[o] = true
	}
	for _, o := range req.Ops {
		if !have[o] {
			s.writeError(w, 403, apierr.OpForbidden, "the caller cannot grant "+o, []string{"hum key show"})
			return
		}
	}
	s.nextID++
	id := fmt.Sprintf("k_01JFR4%020d", s.nextID)
	k := map[string]any{"key_id": id, "kind": req.Kind, "principal": "user:tester", "paths": req.Paths,
		"ops": req.Ops, "can_merge": contains(req.Ops, "merge"), "max_level": maxLevel, "created_at": "2026-12-18T00:00:00Z"}
	if req.Name != "" {
		k["name"] = req.Name
	}
	if req.AgentSession != "" {
		k["agent_session"] = req.AgentSession
	}
	if req.Ticket != "" {
		k["ticket"] = req.Ticket
	}
	if req.ExpiresIn > 0 {
		k["expires_at"] = "2026-12-19T00:00:00Z"
	}
	s.keys[id] = &issuedKey{body: k}
	s.keyOrder = append(s.keyOrder, id)
	secret := "hum_" + fmt.Sprintf("%043d", s.nextID)
	writeJSON(w, 201, map[string]any{"key": s.keyJSON(id, s.keys[id]), "secret": secret})
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// keysRoute serves GET /keys, GET /keys/{id} and DELETE /keys/{id}.
func (s *Server) keysRoute(w http.ResponseWriter, r *http.Request, path string) {
	if path == "/keys" {
		include := r.URL.Query().Get("include_revoked") == "true"
		keys := []any{}
		for _, id := range s.keyOrder {
			if k := s.keys[id]; include || !k.revoked {
				keys = append(keys, s.keyJSON(id, k))
			}
		}
		writeJSON(w, 200, map[string]any{"keys": keys, "next_cursor": nil})
		return
	}
	id := strings.TrimPrefix(path, "/keys/")
	if id == fakeKeyID && r.Method == http.MethodGet {
		writeJSON(w, 200, s.callerKey())
		return
	}
	k, ok := s.keys[id]
	if !ok {
		s.writeError(w, 404, apierr.NotFound, "no key "+id, []string{"hum key list"})
		return
	}
	if r.Method == http.MethodDelete {
		if !k.revoked {
			k.revoked = true
			k.body["revoked_at"] = "2026-12-18T01:00:00Z"
		}
	}
	writeJSON(w, 200, s.keyJSON(id, k))
}
