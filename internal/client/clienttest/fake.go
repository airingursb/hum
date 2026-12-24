// Package clienttest is a small in-memory stand-in for humd's /api/v1, for
// tests of the client, the CLI and hum mcp, and the backend of
// "hum mcp --fake". It serves the response shapes of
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
	// conflicts are the unresolved paths, in the Conflict shape (7.5),
	// against main@conflictSeq.
	conflicts   []map[string]any
	conflictSeq int64
	// seen maps a resolved path to the target blob it was resolved
	// against, so the same target change does not conflict again.
	seen map[string]string
	// closed is when the draft was abandoned, "" while live.
	closed    string
	mergedSeq int64
	kind      string // "commit" for POST /commit's temporary drafts, "" = draft
}

// live reports whether the draft can still be written to.
func (d *draft) live() bool { return d.state == "open" || d.state == "conflicted" }

func (d *draft) conflicted(path string) map[string]any {
	for _, c := range d.conflicts {
		if c["path"] == path {
			return c
		}
	}
	return nil
}

type changedFile struct {
	op, base, newBlob string
	rev               int
}

// changeset is one version of main: what changed against the one before.
type changeset struct {
	seq      int64
	draftID  string
	draftRev int
	message  string
	files    []map[string]any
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
	versions map[int64]map[string]string // seq -> main at that seq
	csets    map[int64]changeset
	drafts   map[string]*draft
	nextID   int
	failures map[string][]Failure // "METHOD /path" -> queue
	idem     map[string]idemRecord
	requests []Request

	audit     []auditRecord
	auditHead string // audit_chain_head.hash
	keys      map[string]*issuedKey
	keyOrder  []string

	// NoAdmin makes admin routes (repos create, imports, exports,
	// webhooks, audit, reclassifications, retention admin) answer 403 OP_FORBIDDEN, as for a
	// key without admin.
	NoAdmin bool
	// JobFailure, when set, makes every import and export job end failed
	// with this code.
	JobFailure apierr.Code

	repos     map[string]map[string]any
	repoOrder []string
	retention map[string]int   // prefix -> keep_versions
	gitMap    map[string]int64 // git sha -> main seq
	jobs      map[string]*job
	events    []map[string]any
	hooks     map[string]map[string]any
	hookOrder []string

	// Modes and large files, for hum follow (follow.go). modes holds the
	// paths of main whose mode is not "file"; modeVers the same per seq.
	modes    map[string]string
	modeVers map[int64]map[string]string
	// InlineLimit, when > 0, makes batch reads of larger files return a
	// download_url (served under /_objects/) instead of the content.
	InlineLimit  int
	objects      map[string]string         // object name -> content
	failObjects  int                       // next downloads that answer 403
	eventFloor   int64                     // events up to this id are cleaned up
	fileErrors   map[string]apierr.Code    // path -> per-file error of batch reads (FailFile)
	retentionOn  bool                      // GET /admin/retention "enabled"
	purged       map[string]map[string]any // blob -> purge record (POST /admin/purge)
	purges       int
	purgeBlocked []string
	holds        map[string]retentionHold // repo name -> hold
	pruned       map[string][]prunedRange // path -> pruned ranges (PruneHistory)
	// staged is each draft's upload area: draft id -> blob -> content.
	staged map[string]map[string]string
	// blobRule is which content counts as available to a draft.
	blobRule BlobRule

	// MaxLevel is the caller key's max_level (v0.2); default 1 (internal).
	// Paths above it are 403 PATH_FORBIDDEN with need_level, or on the
	// concealed level 2 answered as missing (levels.go).
	MaxLevel int
	levels   map[string]int // prefix -> level, SetLevel
	reclass  []ReclassifyJob
}

// New starts a fake humd with the given files on main at seq 1.
func New(files map[string]string) *Server {
	s := &Server{
		CanMerge:  true,
		MaxLevel:  defaultLevel,
		seq:       1,
		main:      map[string]string{},
		versions:  map[int64]map[string]string{},
		csets:     map[int64]changeset{},
		drafts:    map[string]*draft{},
		failures:  map[string][]Failure{},
		idem:      map[string]idemRecord{},
		keys:      map[string]*issuedKey{},
		repos:     map[string]map[string]any{},
		retention: map[string]int{},
		gitMap:    map[string]int64{},
		jobs:      map[string]*job{},
		hooks:     map[string]map[string]any{},
		modes:     map[string]string{},
		modeVers:  map[int64]map[string]string{},
		objects:   map[string]string{},
		staged:    map[string]map[string]string{},
	}
	s.addRepo("hum", "")
	for p, c := range files {
		s.main[p] = c
	}
	s.snapshot("", "import", map[string]string{})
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

// snapshot records main as version s.seq, with the files that differ from
// prev as its changeset.
func (s *Server) snapshot(draftID, message string, prev map[string]string) {
	v := copyFiles(s.main)
	s.versions[s.seq] = v
	s.snapshotModes()
	s.csets[s.seq] = changeset{seq: s.seq, draftID: draftID, message: message, files: diffViews(prev, v, "/")}
}

func copyFiles(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// diffViews returns the DiffEntry objects for paths under prefix that
// differ between from and to, sorted by path.
func diffViews(from, to map[string]string, prefix string) []map[string]any {
	paths := map[string]bool{}
	for p := range from {
		paths[p] = true
	}
	for p := range to {
		paths[p] = true
	}
	sorted := make([]string, 0, len(paths))
	for p := range paths {
		if strings.HasPrefix(p, prefix) || p == prefix {
			sorted = append(sorted, p)
		}
	}
	sort.Strings(sorted)
	out := []map[string]any{}
	for _, p := range sorted {
		a, inA := from[p]
		b, inB := to[p]
		var op string
		switch {
		case inA && inB && a != b:
			op = "modify"
		case !inA && inB:
			op = "add"
		case inA && !inB:
			op = "delete"
		default:
			continue
		}
		out = append(out, map[string]any{"path": p, "op": op,
			"old_blob": nullable(blobOf(from, p)), "new_blob": nullable(blobOf(to, p)),
			"old_mode": modeOf(from, p), "new_mode": modeOf(to, p)})
	}
	return out
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/api/v1")
	body, _ := io.ReadAll(r.Body)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, Request{Method: r.Method, Path: path, Query: r.URL.RawQuery,
		IdempotencyKey: r.Header.Get("Idempotency-Key"), Body: string(body)})

	route := r.Method + " " + path
	if strings.HasPrefix(r.URL.Path, "/_objects/") {
		s.serveObject(w, r) // signed URL: no key, no failures queue
		return
	}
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

	// Read-only POSTs take no Idempotency-Key (9.6).
	write := (r.Method == http.MethodPost && path != "/files:batchGet" && path != "/audit:verify" && path != "/admin/purge:preview" &&
		!strings.HasSuffix(path, "/uploads:check")) ||
		r.Method == http.MethodDelete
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
		s.recordAudit(r.Method, path, k, rw.status, rw.body)
		s.recordEvent(r.Method, path, rw.status, rw.body)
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
	case r.Method == "GET" && path == "/history":
		s.history(w, r)
	case r.Method == "GET" && path == "/diff":
		s.diff(w, r)
	case r.Method == "GET" && strings.HasPrefix(path, "/changesets/"):
		s.changesetJSON(w, r, strings.TrimPrefix(path, "/changesets/"))
	case r.Method == "GET" && path == "/active-changes":
		s.activeChanges(w, r)
	case r.Method == "GET" && path == "/whoami":
		writeJSON(w, 200, s.callerKey())
	case r.Method == "GET" && path == "/refs":
		s.refs(w)
	case r.Method == "GET" && path == "/audit":
		s.listAudit(w, r)
	case r.Method == "POST" && path == "/audit:verify":
		s.verifyAudit(w, body)
	case r.Method == "POST" && path == "/keys":
		s.issueKey(w, body)
	case (r.Method == "GET" || r.Method == "DELETE") && (path == "/keys" || strings.HasPrefix(path, "/keys/")):
		s.keysRoute(w, r, path)
	case r.Method == "POST" && path == "/commit":
		s.commit(w, body)
	case r.Method == "POST" && path == "/drafts":
		s.openDraft(w, body)
	case r.Method == "GET" && path == "/drafts":
		s.listDrafts(w, r)
	case r.Method == "GET" && path == "/retention":
		s.getRetention(w, r)
	case r.Method == "GET" && path == "/resolve":
		s.resolveGit(w, r)
	case r.Method == "GET" && path == "/repos":
		s.listRepos(w)
	case r.Method == "GET" && path == "/events":
		s.listEvents(w, r)
	case r.Method == "GET" && path == "/levels":
		s.listLevels(w)
	case isAdminRoute(r.Method, path) && s.NoAdmin:
		s.writeError(w, 403, apierr.OpForbidden, "the key has no admin", []string{"hum key show"})
	case r.Method == "POST" && path == "/repos":
		s.createRepo(w, body)
	case (r.Method == "GET" && path == "/admin/retention") ||
		(r.Method == "POST" && (path == "/admin/retention:hold" || path == "/admin/retention:release")):
		s.retentionAdmin(w, r, path, body)
	case r.Method == "POST" && (path == "/admin/purge" || path == "/admin/purge:preview"):
		s.purgeRoute(w, path, body)
	case r.Method == "POST" && (path == "/imports" || path == "/exports"):
		s.startJob(w, strings.TrimSuffix(strings.TrimPrefix(path, "/"), "s"), body)
	case r.Method == "GET" && (strings.HasPrefix(path, "/imports/") || strings.HasPrefix(path, "/exports/")):
		kind, id, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		s.getJob(w, strings.TrimSuffix(kind, "s"), id)
	case path == "/webhooks" || strings.HasPrefix(path, "/webhooks/"):
		s.webhooksRoute(w, r, path, body)
	case r.Method == "GET" && path == "/admin/reclassifications":
		s.listReclassifications(w, r)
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
		case r.Method == "GET" && action == "diff":
			s.draftDiff(w, r, d)
		case r.Method == "GET" && action == "conflicts":
			writeJSON(w, 200, s.conflictDetails(d))
		case r.Method == "POST" && action == "scope":
			s.scope(w, d, body)
		case r.Method == "POST" && action == "restore":
			s.restore(w, d)
		case r.Method == "POST" && action == "rebase":
			s.rebase(w, d, body)
		case r.Method == "POST" && action == "resolve":
			s.resolve(w, d, body)
		case r.Method == "POST" && action == "uploads:check":
			s.checkUploads(w, d, body)
		case r.Method == "PUT" && strings.HasPrefix(action, "uploads/"):
			s.upload(w, r, d, strings.TrimPrefix(action, "uploads/"), body)
		case r.Method == "POST" && action == "changes":
			s.changes(w, d, body)
		case r.Method == "POST" && action == "merge":
			s.merge(w, d, body)
		case r.Method == "POST" && action == "abandon":
			if !d.live() {
				s.writeError(w, 409, apierr.DraftClosed, "draft is "+d.state, nil)
				return
			}
			d.state, d.closed = "abandoned", "2026-12-18T02:00:00Z"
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
	if ref == "" || ref == "main" {
		return s.main, nil, nil
	}
	if n, ok := strings.CutPrefix(ref, "main@"); ok {
		seq, err := strconv.ParseInt(n, 10, 64)
		v, found := s.versions[seq]
		if seq == 0 && err == nil {
			v, found = map[string]string{}, true // before the first changeset
		}
		if err != nil || !found {
			return nil, nil, fmt.Errorf("no version %s", ref)
		}
		return v, nil, nil
	}
	if id, ok := strings.CutPrefix(ref, "draft/"); ok {
		id, _, _ = strings.Cut(id, "@")
		d, ok := s.drafts[id]
		if !ok {
			return nil, nil, fmt.Errorf("no draft %s", id)
		}
		v := copyFiles(s.versions[d.baseSeq])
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
	if !ok || s.hidden(path) {
		return map[string]any{"path": path, "exists": false}
	}
	return map[string]any{"path": path, "exists": true, "blob": Blob(c), "mode": "file",
		"size": len(c), "is_text": true, "total_lines": strings.Count(c, "\n"), "content": c, "level": s.levelOf(path)}
}

func (s *Server) readFile(w http.ResponseWriter, r *http.Request) {
	ref := r.URL.Query().Get("ref")
	path := r.URL.Query().Get("path")
	view, d, err := s.view(ref)
	if err != nil {
		s.writeError(w, 400, apierr.InvalidArgument, err.Error(), nil)
		return
	}
	// A concealed path is checked first: pruned or not, it gets exactly
	// the reply of a missing one, never 410.
	if !s.hidden(path) && s.prunedRead(w, path, ref) {
		return
	}
	if _, ok := view[path]; !ok || s.hidden(path) {
		// A concealed path gets exactly the reply of a missing one.
		s.writeError(w, 404, apierr.NotFound, path+" does not exist", []string{"hum ls " + parent(path)})
		return
	}
	if !s.canRead(path) {
		s.levelForbidden(w, path, "read")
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
		// Above the caller's level and not concealed fails the whole call.
		if !s.canRead(f.Path) && !s.hidden(f.Path) {
			s.levelForbidden(w, f.Path, "read")
			return
		}
		if code, ok := s.fileErrors[f.Path]; ok {
			files = append(files, map[string]any{"path": f.Path, "exists": true, "error": string(code)})
			continue
		}
		files = append(files, s.withMode(req.Ref, s.fileResult(view, f.Path)))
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
	ref := r.URL.Query().Get("ref")
	view, _, err := s.view(ref)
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
		if s.hidden(p) {
			continue // concealed: left out of listings
		}
		if name, _, isDir := strings.Cut(rest, "/"); isDir {
			seen[name] = map[string]any{"name": name, "type": "dir", "level": s.levelOf(dir + name + "/")}
		} else {
			mode, typ := s.modeAt(ref, p), "file"
			if mode == "symlink" || mode == "gitlink" {
				typ = mode
			}
			seen[rest] = map[string]any{"name": rest, "type": typ, "mode": mode, "blob": Blob(c), "size": len(c),
				"level": s.levelOf(p)}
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
	names, next := pageNames(names, r.URL.Query().Get("cursor"), r.URL.Query().Get("limit"))
	entries := []any{}
	for _, n := range names {
		entries = append(entries, seen[n])
	}
	w.Header().Set("X-Hum-Seq", strconv.FormatInt(s.seq, 10))
	writeJSON(w, 200, map[string]any{"ref": refName(ref), "seq": s.seq,
		"path": dir, "entries": entries, "next_cursor": next})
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
		files: map[string]string{}, deleted: map[string]bool{}, changed: map[string]changedFile{},
		seen: map[string]string{}}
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
	out := s.draftListJSON(d)
	out["files"] = files
	return out
}

// draftListJSON is a draft as GET /drafts lists it: everything but files.
func (s *Server) draftListJSON(d *draft) map[string]any {
	var merged any
	if d.state == "merged" {
		merged = d.mergedSeq
	}
	kind := d.kind
	if kind == "" {
		kind = "draft"
	}
	return map[string]any{"draft_id": d.id, "kind": kind, "ref": "main", "state": d.state, "rev": d.rev,
		"base":  map[string]any{"ref": "main", "seq": d.baseSeq, "requested": "main", "stacked_on": nil, "stacked_on_rev": nil},
		"title": d.title, "ticket": nil, "owner": "user:tester", "by": provenance(), "paths": d.paths,
		"conflicts": len(d.conflicts), "merged_seq": merged, "merged_unchanged": false,
		"last_active_at": "2026-12-18T00:00:00Z", "expires_at": "2027-01-01T00:00:00Z",
		"closed_at": nullable(d.closed), "restore_until": nullable(restoreUntil(d.closed)),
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
			NewBlob    string  `json:"new_blob"`
			CopyFrom   *struct {
				Path    string `json:"path"`
				Version string `json:"version"`
			} `json:"copy_from"`
			Resolve bool `json:"resolve"`
		} `json:"changes"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.ExpectedRev == nil || len(req.Changes) == 0 {
		s.writeError(w, 400, apierr.InvalidArgument, "expected_rev and changes are required", nil)
		return
	}
	if !d.live() {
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
		if cf := d.conflicted(c.Path); cf != nil {
			if !c.Resolve {
				s.writeErrorDetails(w, 409, apierr.ConflictUnresolved, c.Path+" has an unresolved conflict",
					[]string{"hum conflicts " + d.id, "hum resolve " + d.id + " " + c.Path + " --take draft|target|file"},
					map[string]any{"paths": []string{c.Path}})
				return
			}
			if c.BaseBlob == nil || any(*c.BaseBlob) != cf["target"] {
				s.writeError(w, 409, apierr.BaseMismatch, "base_blob must be the conflict's target", nil)
				return
			}
			continue
		}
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
	// Every copy_from is read before anything is applied, so a rename
	// (delete old + add new copied from old) works in one write.
	contents := make([]string, len(req.Changes))
	for i, c := range req.Changes {
		if c.Op == "delete" {
			continue
		}
		if c.CopyFrom != nil {
			src, _, err := s.view(c.CopyFrom.Version)
			if err != nil {
				s.writeError(w, 404, apierr.NotFound, err.Error(), nil)
				return
			}
			data, ok := src[c.CopyFrom.Path]
			if !ok {
				s.writeError(w, 404, apierr.NotFound, "copy source "+c.CopyFrom.Path+" not found at "+c.CopyFrom.Version, nil)
				return
			}
			contents[i] = data
			continue
		}
		if c.NewBlob != "" {
			data, ok := s.blobContent(d, c.NewBlob, false)
			if !ok {
				s.writeErrorDetails(w, 422, apierr.BlobMissing, "content "+c.NewBlob+" was not uploaded to this draft",
					[]string{"hum write " + c.Path + " --draft " + d.id},
					map[string]any{"missing": []any{map[string]any{"path": c.Path, "sha256": c.NewBlob}}})
				return
			}
			contents[i] = data
			continue
		}
		data, err := base64.StdEncoding.DecodeString(deref(c.ContentB64))
		if err != nil {
			s.writeError(w, 400, apierr.InvalidArgument, "bad content_b64", nil)
			return
		}
		contents[i] = string(data)
	}
	d.rev++
	changed := []any{}
	for i, c := range req.Changes {
		var base, nb string
		if cur, ok := view[c.Path]; ok {
			base = Blob(cur)
		}
		if c.Op == "delete" {
			delete(d.files, c.Path)
			d.deleted[c.Path] = true
		} else {
			d.files[c.Path] = contents[i]
			delete(d.deleted, c.Path)
			nb = Blob(contents[i])
		}
		d.changed[c.Path] = changedFile{op: c.Op, base: base, newBlob: nb, rev: d.rev}
		d.dropConflict(c.Path)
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
	if !d.live() {
		s.writeErrorDetails(w, 409, apierr.DraftClosed, "draft is "+d.state, []string{"hum draft show " + d.id},
			map[string]any{"state": d.state})
		return
	}
	if len(d.conflicts) > 0 {
		s.writeErrorDetails(w, 409, apierr.ConflictUnresolved, "draft has unresolved conflicts",
			[]string{"hum conflicts " + d.id}, map[string]any{"paths": conflictPaths(d.conflicts)})
		return
	}
	if req.Rev != d.rev {
		s.writeErrorDetails(w, 412, apierr.RevMismatch, "draft is at another revision",
			[]string{"hum draft show " + d.id}, map[string]any{"expected": req.Rev, "current": d.rev})
		return
	}
	if cs := s.conflictsWith(d, s.main); len(cs) > 0 {
		d.conflicts, d.conflictSeq = cs, s.seq
		d.state = "conflicted"
		s.writeMergeConflict(w, d)
		return
	}
	prev := copyFiles(s.main)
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
	d.state, d.mergedSeq = "merged", s.seq
	var hash any
	if !unchanged {
		s.seq++
		hash = Blob(fmt.Sprintf("changeset %d", s.seq))
		s.snapshot(d.id, d.title, prev)
		s.csets[s.seq] = changeset{seq: s.seq, draftID: d.id, draftRev: d.rev, message: d.title, files: s.csets[s.seq].files}
	}
	d.mergedSeq = s.seq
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

// scopeOf returns the declared path or prefix of scope that covers path.
func scopeOf(path string, scope []string) string {
	for _, p := range scope {
		if path == p || (strings.HasSuffix(p, "/") && strings.HasPrefix(path, p)) {
			return p
		}
	}
	return ""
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

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if s.hidden(path) {
		s.writeError(w, 404, apierr.NotFound, path+" has no history", []string{"hum ls " + parent(path)})
		return
	}
	if !s.canRead(path) {
		s.levelForbidden(w, path, "read")
		return
	}
	entries := []any{}
	for seq := s.seq; seq >= 1; seq-- {
		cs := s.csets[seq]
		for _, f := range cs.files {
			if f["path"] != path {
				continue
			}
			e := map[string]any{"kind": "change", "ref": "main", "seq": seq, "op": f["op"],
				"old_blob": f["old_blob"], "new_blob": f["new_blob"], "message": cs.message,
				"draft_id": nullable(cs.draftID), "by": provenance(),
				"created_at": "2026-12-18T00:00:00Z"}
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		s.writeError(w, 404, apierr.NotFound, path+" has no history", []string{"hum ls " + parent(path)})
		return
	}
	if r.URL.Query().Get("expand") != "true" {
		entries = s.foldPruned(path, entries)
	}
	writeJSON(w, 200, map[string]any{"path": path, "entries": entries, "next_cursor": nil})
}

func (s *Server) diff(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	unified, ok := s.diffFormat(w, r)
	if !ok {
		return
	}
	from, _, err := s.view(q.Get("from"))
	if err == nil {
		var to map[string]string
		if to, _, err = s.view(q.Get("to")); err == nil {
			entries := s.diffModes(q.Get("from"), q.Get("to"), from, to, q.Get("prefix"))
			if unified {
				addUnified(entries, from, to)
			}
			writeJSON(w, 200, map[string]any{"from": s.resolved(q.Get("from")), "to": s.resolved(q.Get("to")),
				"entries": entries})
			return
		}
	}
	s.writeError(w, 404, apierr.NotFound, err.Error(), nil)
}

// resolved names a version the way responses do: main becomes main@<seq>.
func (s *Server) resolved(ref string) string {
	if ref == "" || ref == "main" {
		return fmt.Sprintf("main@%d", s.seq)
	}
	return ref
}

func (s *Server) changesetJSON(w http.ResponseWriter, r *http.Request, seqText string) {
	seq, err := strconv.ParseInt(seqText, 10, 64)
	if err != nil || seq < 1 {
		s.writeError(w, 400, apierr.InvalidArgument, "seq must be an integer of 1 or more", nil)
		return
	}
	cs, ok := s.csets[seq]
	if ref := r.URL.Query().Get("ref"); !ok || (ref != "" && ref != "main") {
		s.writeError(w, 404, apierr.NotFound, "no changeset "+seqText, []string{"hum refs"})
		return
	}
	kind := "normal"
	if cs.draftID == "" {
		kind = "import"
	}
	var draftRev any
	if cs.draftRev > 0 {
		draftRev = cs.draftRev
	}
	visible := s.visibleFiles(cs.files)
	if len(cs.files) > 0 && len(visible) == 0 {
		// None of its files readable: the HiddenChangeset placeholder.
		writeJSON(w, 200, map[string]any{"hidden": true, "ref": "main", "seq": seq, "created_at": "2026-12-18T00:00:00Z"})
		return
	}
	files := []any{}
	for _, f := range visible {
		cf := map[string]any{}
		for k, v := range f {
			cf[k] = v
		}
		cf["merge_kind"] = "as_is"
		files = append(files, cf)
	}
	writeJSON(w, 200, map[string]any{"ref": "main", "seq": seq, "hash": Blob(fmt.Sprintf("changeset %d", seq)),
		"parent_hash": Blob(fmt.Sprintf("changeset %d", seq-1)), "kind": kind, "message": cs.message,
		"by": provenance(), "draft_id": nullable(cs.draftID), "draft_rev": draftRev, "auto_merged_files": 0,
		"file_count": len(files), "files": files, "created_at": "2026-12-18T00:00:00Z"})
}

// activeChanges reports open drafts that changed or declared the paths.
func (s *Server) activeChanges(w http.ResponseWriter, r *http.Request) {
	paths := strings.Split(r.URL.Query().Get("paths"), ",")
	exclude := r.URL.Query().Get("exclude_draft")
	ids := make([]string, 0, len(s.drafts))
	for id := range s.drafts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	items := []any{}
	for _, p := range paths {
		for _, id := range ids {
			d := s.drafts[id]
			if d.state != "open" || id == exclude {
				continue
			}
			item := map[string]any{"path": p, "draft_id": id, "title": d.title, "owner": "user:tester",
				"rev": d.rev, "state": d.state, "last_active_at": "2026-12-18T00:00:00Z",
				"expires_at": "2027-01-01T00:00:00Z"}
			if _, ok := d.changed[p]; ok {
				item["how"] = "modified"
			} else if scope := scopeOf(p, d.paths); scope != "" {
				item["how"], item["scope"] = "declared", scope
			} else {
				continue
			}
			items = append(items, item)
		}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (d *draft) dropConflict(path string) {
	for i, c := range d.conflicts {
		if c["path"] == path {
			t, _ := c["target"].(string)
			d.seen[path] = t
			d.conflicts = append(d.conflicts[:i], d.conflicts[i+1:]...)
			break
		}
	}
	if len(d.conflicts) == 0 && d.state == "conflicted" {
		d.state = "open"
	}
}

func conflictPaths(cs []map[string]any) []any {
	out := []any{}
	for _, c := range cs {
		out = append(out, c["path"])
	}
	return out
}

// conflictsWith returns the draft's changed paths that target also changed
// since the draft's base, to different content. It is not diff3: any such
// path is a conflict.
func (s *Server) conflictsWith(d *draft, target map[string]string) []map[string]any {
	base := s.versions[d.baseSeq]
	view, _, _ := s.view("draft/" + d.id)
	paths := make([]string, 0, len(d.changed))
	for p := range d.changed {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := []map[string]any{}
	for _, p := range paths {
		b, inBase := base[p]
		t, inTarget := target[p]
		v, inDraft := view[p]
		if inBase == inTarget && b == t {
			continue // target did not touch it
		}
		if inDraft == inTarget && v == t {
			continue // both sides ended the same
		}
		if seen, ok := d.seen[p]; ok && seen == blobOf(target, p) {
			continue // resolved against this very target
		}
		kind := "both_modified"
		switch {
		case !inBase:
			kind = "add_add"
		case !inTarget || !inDraft:
			kind = "modify_delete"
		}
		out = append(out, map[string]any{"path": p, "kind": kind, "strategy": "text",
			"base": nullable(blobOf(base, p)), "target": nullable(blobOf(target, p)), "draft": nullable(blobOf(view, p)),
			"target_changes": []any{map[string]any{"seq": s.seq, "author": "user:other", "agent_session": nil,
				"draft_id": nil, "ticket": nil}},
			"resolve": []string{"draft", "target", "content"}})
	}
	return out
}

func (s *Server) conflictDetails(d *draft) map[string]any {
	conflicts, against := d.conflicts, fmt.Sprintf("main@%d", d.conflictSeq)
	if len(conflicts) == 0 {
		// as humd: the same object with an empty list and no "against"
		conflicts, against = []map[string]any{}, ""
	}
	return map[string]any{"draft_id": d.id, "rev": d.rev, "base_seq": d.baseSeq,
		"against": against, "conflicts": conflicts}
}

func (s *Server) writeMergeConflict(w http.ResponseWriter, d *draft) {
	p := d.conflicts[0]["path"].(string)
	s.writeErrorDetails(w, 409, apierr.MergeConflict, fmt.Sprintf("%d file(s) conflict with main", len(d.conflicts)),
		[]string{"hum conflicts " + d.id, "hum sync " + d.id, "hum resolve " + d.id + " " + p + " --take draft|target|file"},
		s.conflictDetails(d))
}

func (s *Server) draftDiff(w http.ResponseWriter, r *http.Request, d *draft) {
	unified, ok := s.diffFormat(w, r)
	if !ok {
		return
	}
	view, _, _ := s.view("draft/" + d.id)
	entries := diffViews(s.versions[d.baseSeq], view, "/")
	if unified {
		addUnified(entries, s.versions[d.baseSeq], view)
	}
	writeJSON(w, 200, map[string]any{"from": fmt.Sprintf("main@%d", d.baseSeq),
		"to": fmt.Sprintf("draft/%s@r%d", d.id, d.rev), "entries": entries})
}

func (s *Server) rebase(w http.ResponseWriter, d *draft, body []byte) {
	var req struct {
		ExpectedRev *int   `json:"expected_rev"`
		To          string `json:"to"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.ExpectedRev == nil {
		s.writeError(w, 400, apierr.InvalidArgument, "expected_rev is required", nil)
		return
	}
	if !d.live() {
		s.writeError(w, 409, apierr.DraftClosed, "draft is "+d.state, nil)
		return
	}
	if *req.ExpectedRev != d.rev {
		s.writeErrorDetails(w, 412, apierr.RevMismatch, "draft is at another revision",
			[]string{"hum draft show " + d.id}, map[string]any{"expected": *req.ExpectedRev, "current": d.rev})
		return
	}
	to := s.seq
	if n, ok := strings.CutPrefix(req.To, "main@"); ok {
		v, err := strconv.ParseInt(n, 10, 64)
		if _, found := s.versions[v]; err != nil || !found {
			s.writeError(w, 404, apierr.NotFound, "no version "+req.To, nil)
			return
		}
		to = v
	}
	conflicts := s.conflictsWith(d, s.versions[to])
	d.baseSeq = to
	d.rev++
	if len(conflicts) > 0 {
		d.conflicts, d.conflictSeq, d.state = conflicts, to, "conflicted"
		s.writeMergeConflict(w, d)
		return
	}
	writeJSON(w, 200, map[string]any{"draft_id": d.id, "rev": d.rev, "state": d.state, "base_seq": d.baseSeq,
		"changed": []any{}, "auto_merged": []any{}, "active_changes": []any{}})
}

func (s *Server) resolve(w http.ResponseWriter, d *draft, body []byte) {
	var req struct {
		ExpectedRev *int `json:"expected_rev"`
		Resolutions []struct {
			Path       string  `json:"path"`
			Take       string  `json:"take"`
			ContentB64 *string `json:"content_b64"`
		} `json:"resolutions"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.ExpectedRev == nil || len(req.Resolutions) == 0 {
		s.writeError(w, 400, apierr.InvalidArgument, "expected_rev and resolutions are required", nil)
		return
	}
	if !d.live() {
		s.writeError(w, 409, apierr.DraftClosed, "draft is "+d.state, nil)
		return
	}
	if *req.ExpectedRev != d.rev {
		s.writeErrorDetails(w, 412, apierr.RevMismatch, "draft is at another revision",
			[]string{"hum draft show " + d.id}, map[string]any{"expected": *req.ExpectedRev, "current": d.rev})
		return
	}
	for _, r := range req.Resolutions {
		if d.conflicted(r.Path) == nil {
			s.writeError(w, 400, apierr.InvalidArgument, r.Path+" has no conflict", []string{"hum conflicts " + d.id})
			return
		}
		if r.Take == "content" && r.ContentB64 == nil {
			s.writeError(w, 400, apierr.InvalidArgument, "take content needs content_b64", nil)
			return
		}
	}
	d.rev++
	changed := []any{}
	target := s.versions[d.conflictSeq]
	for _, r := range req.Resolutions {
		view, _, _ := s.view("draft/" + d.id)
		newBlob := blobOf(view, r.Path) // take draft keeps it
		switch r.Take {
		case "target":
			delete(d.files, r.Path)
			delete(d.deleted, r.Path)
			delete(d.changed, r.Path)
			newBlob = blobOf(target, r.Path)
		case "content":
			data, _ := base64.StdEncoding.DecodeString(*r.ContentB64)
			d.files[r.Path] = string(data)
			delete(d.deleted, r.Path)
			newBlob = Blob(string(data))
			d.changed[r.Path] = changedFile{op: "modify", base: blobOf(target, r.Path), newBlob: newBlob, rev: d.rev}
		}
		d.dropConflict(r.Path)
		changed = append(changed, map[string]any{"path": r.Path, "op": "modify", "rev": d.rev,
			"base_blob": nullable(blobOf(target, r.Path)), "new_blob": nullable(newBlob), "mode": "file"})
	}
	writeJSON(w, 200, map[string]any{"draft_id": d.id, "rev": d.rev, "state": d.state, "base_seq": d.baseSeq,
		"changed": changed, "auto_merged": []any{}, "active_changes": []any{}})
}
