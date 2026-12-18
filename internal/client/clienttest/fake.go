// Package clienttest is a small in-memory stand-in for humd's /api/v1, for
// tests of the client and the CLI. It serves the response shapes of
// api/openapi.yaml for the endpoints the client calls, enforces the
// Idempotency-Key rules of 9.6, and can be told to fail the next calls of a
// route to exercise retries.
package clienttest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/airingursb/hum/internal/apierr"
)

// Key is the access key the fake accepts.
const Key = "hum_testkey000000000000000000000000000000000000"

// Request is one request the fake received.
type Request struct {
	Method         string
	Path           string // without /api/v1
	Query          string
	IdempotencyKey string
	Body           string
}

// Failure is an error to return instead of handling a request.
type Failure struct {
	Status     int
	Code       apierr.Code
	RetryAfter string // Retry-After header value, "" for none
	RawBody    string // when set, sent as is instead of the error object
}

type draft struct {
	id      string
	title   string
	paths   []string
	baseSeq int64
	rev     int
	state   string
	files   map[string]string // path -> content in the draft view (changed paths only)
	deleted map[string]bool
	changed map[string]changedFile
}

type changedFile struct {
	op, base, newBlob string
	rev               int
}

type idemRecord struct {
	bodyHash string
	status   int
	body     []byte
}

// Server is the fake humd.
type Server struct {
	*httptest.Server

	// CanMerge is the merge permission of Key; default true.
	CanMerge bool

	mu       sync.Mutex
	seq      int64
	main     map[string]string
	drafts   map[string]*draft
	nextID   int
	failures map[string][]Failure // "METHOD /path" -> queue
	idem     map[string]idemRecord
	requests []Request
}

// New starts a fake humd with the given files on main at seq 1.
func New(files map[string]string) *Server {
	s := &Server{
		CanMerge: true,
		seq:      1,
		main:     map[string]string{},
		drafts:   map[string]*draft{},
		failures: map[string][]Failure{},
		idem:     map[string]idemRecord{},
	}
	for p, c := range files {
		s.main[p] = c
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Fail makes the next len(fs) requests to "METHOD /path" (path without
// /api/v1, e.g. "POST /drafts") return these failures in order.
func (s *Server) Fail(route string, fs ...Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[route] = append(s.failures[route], fs...)
}

// Requests returns the requests received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// MainFile returns the content of path on main.
func (s *Server) MainFile(path string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.main[path]
	return c, ok
}

// Seq returns the main head.
func (s *Server) Seq() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seq
}

// Blob is the content hash the fake reports, "sha256:<hex>".
func Blob(content string) string {
	h := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(h[:])
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/api/v1")
	body, _ := io.ReadAll(r.Body)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, Request{Method: r.Method, Path: path, Query: r.URL.RawQuery,
		IdempotencyKey: r.Header.Get("Idempotency-Key"), Body: string(body)})

	route := r.Method + " " + path
	if q := s.failures[route]; len(q) > 0 {
		f := q[0]
		s.failures[route] = q[1:]
		if f.RetryAfter != "" {
			w.Header().Set("Retry-After", f.RetryAfter)
		}
		if f.RawBody != "" {
			w.WriteHeader(f.Status)
			_, _ = w.Write([]byte(f.RawBody))
			return
		}
		s.writeError(w, f.Status, f.Code, "injected failure", nil)
		return
	}

	if r.Header.Get("Authorization") != "Bearer "+Key {
		s.writeError(w, 401, apierr.Unauthenticated, "missing or unknown key", nil)
		return
	}

	write := r.Method == http.MethodPost && path != "/files:batchGet"
	var idemID string
	if write {
		k := r.Header.Get("Idempotency-Key")
		if k == "" {
			s.writeError(w, 400, apierr.IdemKeyRequired, "write without Idempotency-Key", nil)
			return
		}
		idemID = route + "\x00" + k
		h := sha256.Sum256(body)
		if rec, ok := s.idem[idemID]; ok {
			if rec.bodyHash != string(h[:]) {
				s.writeError(w, 422, apierr.IdemKeyReused, "same key, different body", nil)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Idempotent-Replayed", "true")
			w.WriteHeader(rec.status)
			_, _ = w.Write(rec.body)
			return
		}
		rw := &recorder{ResponseWriter: w}
		s.route(rw, r, path, body)
		if rw.status < 500 {
			s.idem[idemID] = idemRecord{bodyHash: string(h[:]), status: rw.status, body: rw.body}
		}
		return
	}
	s.route(w, r, path, body)
}

type recorder struct {
	http.ResponseWriter
	status int
	body   []byte
}

func (r *recorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }
func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = 200
	}
	r.body = append(r.body, b...)
	return r.ResponseWriter.Write(b)
}

func (s *Server) route(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	switch {
	case r.Method == "GET" && path == "/files":
		s.readFile(w, r)
	case r.Method == "POST" && path == "/files:batchGet":
		s.batchGet(w, body)
	case r.Method == "GET" && path == "/tree":
		s.tree(w, r)
	case r.Method == "GET" && path == "/whoami":
		writeJSON(w, 200, map[string]any{"key_id": "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", "kind": "person",
			"principal": "user:tester", "paths": []string{"/hum/"}, "ops": s.ops(), "can_merge": s.CanMerge,
			"created_at": "2026-12-18T00:00:00Z"})
	case r.Method == "POST" && path == "/drafts":
		s.openDraft(w, body)
	case strings.HasPrefix(path, "/drafts/"):
		rest := strings.TrimPrefix(path, "/drafts/")
		id, action, _ := strings.Cut(rest, "/")
		d, ok := s.drafts[id]
		if !ok {
			s.writeError(w, 404, apierr.NotFound, "no draft "+id, []string{"hum draft list"})
			return
		}
		switch {
		case r.Method == "GET" && action == "":
			writeJSON(w, 200, s.draftJSON(d))
		case r.Method == "POST" && action == "changes":
			s.changes(w, d, body)
		case r.Method == "POST" && action == "merge":
			s.merge(w, d, body)
		case r.Method == "POST" && action == "abandon":
			if d.state != "open" {
				s.writeError(w, 409, apierr.DraftClosed, "draft is "+d.state, nil)
				return
			}
			d.state = "abandoned"
			writeJSON(w, 200, s.draftJSON(d))
		default:
			s.writeError(w, 404, apierr.NotFound, "no route", nil)
		}
	default:
		s.writeError(w, 404, apierr.NotFound, "no route "+r.Method+" "+path, nil)
	}
}

func (s *Server) ops() []string {
	if s.CanMerge {
		return []string{"read", "write", "merge"}
	}
	return []string{"read", "write"}
}

// view returns the files visible at ref ("", "main", "main@N", "draft/d_...").
func (s *Server) view(ref string) (map[string]string, *draft, error) {
	if ref == "" || ref == "main" || strings.HasPrefix(ref, "main@") {
		return s.main, nil, nil
	}
	if id, ok := strings.CutPrefix(ref, "draft/"); ok {
		id, _, _ = strings.Cut(id, "@")
		d, ok := s.drafts[id]
		if !ok {
			return nil, nil, fmt.Errorf("no draft %s", id)
		}
		v := map[string]string{}
		for p, c := range s.main {
			v[p] = c
		}
		for p := range d.deleted {
			delete(v, p)
		}
		for p, c := range d.files {
			v[p] = c
		}
		return v, d, nil
	}
	return nil, nil, fmt.Errorf("version %q not supported", ref)
}

func (s *Server) fileResult(view map[string]string, path string) map[string]any {
	c, ok := view[path]
	if !ok {
		return map[string]any{"path": path, "exists": false}
	}
	return map[string]any{"path": path, "exists": true, "blob": Blob(c), "mode": "file",
		"size": len(c), "is_text": true, "total_lines": strings.Count(c, "\n"), "content": c}
}

func (s *Server) readFile(w http.ResponseWriter, r *http.Request) {
	ref := r.URL.Query().Get("ref")
	path := r.URL.Query().Get("path")
	view, d, err := s.view(ref)
	if err != nil {
		s.writeError(w, 400, apierr.InvalidArgument, err.Error(), nil)
		return
	}
	if _, ok := view[path]; !ok {
		s.writeError(w, 404, apierr.NotFound, path+" does not exist", []string{"hum ls " + parent(path)})
		return
	}
	res := s.fileResult(view, path)
	res["ref"], res["seq"], res["draft_rev"], res["active_changes"] = refName(ref), s.seq, nil, []any{}
	if d != nil {
		res["draft_rev"] = d.rev
		w.Header().Set("X-Hum-Draft-Rev", strconv.Itoa(d.rev))
	}
	w.Header().Set("X-Hum-Seq", strconv.FormatInt(s.seq, 10))
	writeJSON(w, 200, res)
}

func (s *Server) batchGet(w http.ResponseWriter, body []byte) {
	var req struct {
		Ref   string `json:"ref"`
		Files []struct {
			Path string `json:"path"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Files) == 0 {
		s.writeError(w, 400, apierr.InvalidArgument, "bad body", nil)
		return
	}
	view, _, err := s.view(req.Ref)
	if err != nil {
		s.writeError(w, 400, apierr.InvalidArgument, err.Error(), nil)
		return
	}
	files := []any{}
	for _, f := range req.Files {
		files = append(files, s.fileResult(view, f.Path))
	}
	writeJSON(w, 200, map[string]any{"ref": refName(req.Ref), "seq": s.seq, "draft_rev": nil,
		"files": files, "active_changes": []any{}})
}

func (s *Server) tree(w http.ResponseWriter, r *http.Request) {
	dir := r.URL.Query().Get("path")
	if !strings.HasSuffix(dir, "/") {
		s.writeError(w, 400, apierr.InvalidPath, "directory must end with /", []string{"hum help paths"})
		return
	}
	view, _, err := s.view(r.URL.Query().Get("ref"))
	if err != nil {
		s.writeError(w, 400, apierr.InvalidArgument, err.Error(), nil)
		return
	}
	seen := map[string]map[string]any{}
	for p, c := range view {
		rest, ok := strings.CutPrefix(p, dir)
		if !ok {
			continue
		}
		if name, _, isDir := strings.Cut(rest, "/"); isDir {
			seen[name] = map[string]any{"name": name, "type": "dir"}
		} else {
			seen[rest] = map[string]any{"name": rest, "type": "file", "mode": "file", "blob": Blob(c), "size": len(c)}
		}
	}
	if len(seen) == 0 && dir != "/" {
		s.writeError(w, 404, apierr.NotFound, dir+" does not exist", nil)
		return
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	entries := []any{}
	for _, n := range names {
		entries = append(entries, seen[n])
	}
	w.Header().Set("X-Hum-Seq", strconv.FormatInt(s.seq, 10))
	writeJSON(w, 200, map[string]any{"ref": refName(r.URL.Query().Get("ref")), "seq": s.seq,
		"path": dir, "entries": entries, "next_cursor": nil})
}

func (s *Server) openDraft(w http.ResponseWriter, body []byte) {
	var req struct {
		Title string   `json:"title"`
		Paths []string `json:"paths"`
		Base  string   `json:"base"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Title == "" || len(req.Paths) == 0 {
		s.writeError(w, 400, apierr.InvalidArgument, "title and paths are required", []string{"hum draft new --help"})
		return
	}
	for _, p := range req.Paths {
		if !strings.HasPrefix(p, "/hum/") {
			s.writeError(w, 403, apierr.PathForbidden, "key cannot write "+p, []string{"hum key show"})
			return
		}
	}
	s.nextID++
	id := fmt.Sprintf("d_01JFR2K9Q8AB3CD4EF5GH6JK%02d", s.nextID)
	d := &draft{id: id, title: req.Title, paths: req.Paths, baseSeq: s.seq, state: "open",
		files: map[string]string{}, deleted: map[string]bool{}, changed: map[string]changedFile{}}
	s.drafts[id] = d
	requested := req.Base
	if requested == "" {
		requested = "main"
	}
	writeJSON(w, 201, map[string]any{"draft_id": id, "state": "open", "rev": 0,
		"base":  map[string]any{"ref": "main", "seq": s.seq, "requested": requested, "stacked_on": nil, "stacked_on_rev": nil},
		"paths": req.Paths, "expires_at": "2027-01-01T00:00:00Z", "active_changes": []any{}})
}

func (s *Server) draftJSON(d *draft) map[string]any {
	paths := make([]string, 0, len(d.changed))
	for p := range d.changed {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	files := []any{}
	for _, p := range paths {
		f := d.changed[p]
		files = append(files, map[string]any{"path": p, "op": f.op, "base_blob": nullable(f.base),
			"new_blob": nullable(f.newBlob), "mode": "file", "rev": f.rev})
	}
	return map[string]any{"draft_id": d.id, "ref": "main", "state": d.state, "rev": d.rev,
		"base":  map[string]any{"ref": "main", "seq": d.baseSeq, "requested": "main"},
		"title": d.title, "owner": "user:tester", "paths": d.paths, "files": files, "conflicts": 0,
		"merged_seq": nil, "expires_at": "2027-01-01T00:00:00Z",
		"created_at": "2026-12-18T00:00:00Z", "updated_at": "2026-12-18T00:00:00Z"}
}

func (s *Server) changes(w http.ResponseWriter, d *draft, body []byte) {
	var req struct {
		ExpectedRev *int `json:"expected_rev"`
		Changes     []struct {
			Path       string  `json:"path"`
			Op         string  `json:"op"`
			BaseBlob   *string `json:"base_blob"`
			ContentB64 *string `json:"content_b64"`
		} `json:"changes"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.ExpectedRev == nil || len(req.Changes) == 0 {
		s.writeError(w, 400, apierr.InvalidArgument, "expected_rev and changes are required", nil)
		return
	}
	if d.state != "open" {
		s.writeError(w, 409, apierr.DraftClosed, "draft is "+d.state, nil)
		return
	}
	view, _, _ := s.view("draft/" + d.id)
	for _, c := range req.Changes {
		if !inScope(c.Path, d.paths) {
			s.writeErrorDetails(w, 422, apierr.OutOfDraftScope, c.Path+" is outside the draft scope",
				[]string{"hum draft scope " + d.id + " --add " + c.Path},
				map[string]any{"paths": []string{c.Path}, "scope": d.paths})
			return
		}
	}
	if *req.ExpectedRev != d.rev {
		s.writeErrorDetails(w, 412, apierr.RevMismatch, "draft is at another revision",
			[]string{"hum draft show " + d.id}, map[string]any{"expected": *req.ExpectedRev, "current": d.rev})
		return
	}
	for _, c := range req.Changes {
		cur, exists := view[c.Path]
		switch c.Op {
		case "add":
			if exists {
				s.writeError(w, 409, apierr.BaseMismatch, c.Path+" already exists", nil)
				return
			}
		case "modify", "delete":
			if !exists || c.BaseBlob == nil || *c.BaseBlob != Blob(cur) {
				s.writeErrorDetails(w, 409, apierr.BaseMismatch, "base_blob does not match the draft view",
					[]string{"hum cat " + c.Path + " --ref draft/" + d.id},
					map[string]any{"paths": []any{map[string]any{"path": c.Path, "expected": c.BaseBlob, "actual": nullable(blobOf(view, c.Path))}}})
				return
			}
		default:
			s.writeError(w, 400, apierr.InvalidArgument, "unsupported op "+c.Op, nil)
			return
		}
	}
	d.rev++
	changed := []any{}
	for _, c := range req.Changes {
		var base, nb string
		if cur, ok := view[c.Path]; ok {
			base = Blob(cur)
		}
		if c.Op == "delete" {
			delete(d.files, c.Path)
			d.deleted[c.Path] = true
		} else {
			data, err := base64.StdEncoding.DecodeString(deref(c.ContentB64))
			if err != nil {
				s.writeError(w, 400, apierr.InvalidArgument, "bad content_b64", nil)
				return
			}
			d.files[c.Path] = string(data)
			delete(d.deleted, c.Path)
			nb = Blob(string(data))
		}
		d.changed[c.Path] = changedFile{op: c.Op, base: base, newBlob: nb, rev: d.rev}
		changed = append(changed, map[string]any{"path": c.Path, "op": c.Op, "rev": d.rev,
			"base_blob": nullable(base), "new_blob": nullable(nb), "mode": "file"})
	}
	writeJSON(w, 200, map[string]any{"draft_id": d.id, "rev": d.rev, "state": d.state, "base_seq": d.baseSeq,
		"changed": changed, "auto_merged": []any{}, "active_changes": []any{}})
}

func (s *Server) merge(w http.ResponseWriter, d *draft, body []byte) {
	var req struct {
		Rev int `json:"rev"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Rev < 1 {
		s.writeError(w, 400, apierr.InvalidArgument, "rev must be at least 1", nil)
		return
	}
	if !s.CanMerge {
		s.writeError(w, 403, apierr.MergeNotAllowed, "key has no merge",
			[]string{fmt.Sprintf("hum submit %s --rev %d", d.id, d.rev)})
		return
	}
	if d.state != "open" {
		s.writeErrorDetails(w, 409, apierr.DraftClosed, "draft is "+d.state, []string{"hum draft show " + d.id},
			map[string]any{"state": d.state})
		return
	}
	if req.Rev != d.rev {
		s.writeErrorDetails(w, 412, apierr.RevMismatch, "draft is at another revision",
			[]string{"hum draft show " + d.id}, map[string]any{"expected": req.Rev, "current": d.rev})
		return
	}
	unchanged := true
	for p := range d.deleted {
		if _, ok := s.main[p]; ok {
			unchanged = false
			delete(s.main, p)
		}
	}
	for p, c := range d.files {
		if s.main[p] != c {
			unchanged = false
		}
		s.main[p] = c
	}
	d.state = "merged"
	var hash any
	if !unchanged {
		s.seq++
		hash = Blob(fmt.Sprintf("changeset %d", s.seq))
	}
	writeJSON(w, 200, map[string]any{"merged": true, "unchanged": unchanged, "ref": "main", "seq": s.seq,
		"changeset_hash": hash, "auto_merged": []any{}, "dropped": []any{}, "attempts": 1})
}

func (s *Server) writeError(w http.ResponseWriter, status int, code apierr.Code, msg string, next []string) {
	s.writeErrorDetails(w, status, code, msg, next, map[string]any{})
}

func (s *Server) writeErrorDetails(w http.ResponseWriter, status int, code apierr.Code, msg string, next []string, details any) {
	if next == nil {
		next = apierr.Specs[code].Next
	}
	if next == nil {
		next = []string{}
	}
	w.Header().Set("X-Request-Id", "req_test")
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg, "next": next,
		"details": details, "request_id": "req_test", "retryable": apierr.Specs[code].Retryable}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func inScope(path string, scope []string) bool {
	for _, p := range scope {
		if path == p || (strings.HasSuffix(p, "/") && strings.HasPrefix(path, p)) {
			return true
		}
	}
	return false
}

func refName(ref string) string {
	if ref == "" {
		return "main"
	}
	ref, _, _ = strings.Cut(ref, "@")
	return ref
}

func parent(p string) string {
	i := strings.LastIndexByte(strings.TrimSuffix(p, "/"), '/')
	return p[:i+1]
}

func blobOf(view map[string]string, path string) string {
	if c, ok := view[path]; ok {
		return Blob(c)
	}
	return ""
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
