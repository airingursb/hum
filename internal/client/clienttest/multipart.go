package clienttest

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
)

// Multipart uploads (openapi uploads:start, /sign, /complete, GET and
// DELETE …/uploads/{upload}; D46). Parts are PUT to signed URLs under
// /_parts/{n} on the fake itself, written to a temporary directory, so
// large uploads cost disk rather than memory until they are verified. To
// fail part PUTs, Fail("PUT /_parts/<n>", ...) works like any route.

// maxMultipart is the multipart limit (openapi UploadStartRequest.size).
const maxMultipart int64 = 2 << 30

// MultipartOptions tunes the fake's multipart uploads.
type MultipartOptions struct {
	// PartSize is the part size of new uploads; 0 means 16 MiB.
	PartSize int64
	// URLLifetime is how long a signed part URL works; 0 means 5 minutes.
	URLLifetime time.Duration
	// Disabled makes uploads:start answer 503 UNAVAILABLE, as on a
	// deployment whose object store has no multipart support.
	Disabled bool
	// VerifyAfterGets is how many GETs of a received upload answer
	// received before it is read back; 0 reads it back on the first.
	VerifyAfterGets int
}

type mpUpload struct {
	id, draft, path, sha string
	size, partSize       int64
	count                int
	state, voidReason    string
	expires              time.Time
	verifiedAt           string
	parts                map[int]int64 // part -> bytes held
	gets                 int
}

func (u *mpUpload) partLen(n int) int64 {
	if n == u.count {
		return u.size - int64(n-1)*u.partSize
	}
	return u.partSize
}

// SetMultipart sets how multipart uploads behave from now on.
func (s *Server) SetMultipart(o MultipartOptions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mpOpts = o
}

// LoseParts makes the next complete find these parts missing in storage,
// as if they had been lost (BLOB_MISSING with missing_parts).
func (s *Server) LoseParts(parts ...int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mpLose = append(s.mpLose, parts...)
}

// CorruptNextReadBack makes the next read-back of a received upload find
// other content than declared (void, hash_mismatch).
func (s *Server) CorruptNextReadBack() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mpCorrupt++
}

// MultipartUpload is a multipart upload as the fake holds it.
type MultipartUpload struct {
	ID, DraftID, Path, SHA256 string
	Size, PartSize            int64
	PartCount                 int
	State, VoidReason         string
	// PartsHeld lists the parts storage holds, ascending.
	PartsHeld []int
}

// MultipartUploads lists the multipart uploads started so far, oldest
// first.
func (s *Server) MultipartUploads() []MultipartUpload {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]MultipartUpload, 0, len(s.mpOrder))
	for _, id := range s.mpOrder {
		u := s.mp[id]
		held := make([]int, 0, len(u.parts))
		for n := range u.parts {
			held = append(held, n)
		}
		slices.Sort(held)
		out = append(out, MultipartUpload{ID: u.id, DraftID: u.draft, Path: u.path, SHA256: u.sha, Size: u.size, PartSize: u.partSize,
			PartCount: u.count, State: u.state, VoidReason: u.voidReason, PartsHeld: held})
	}
	return out
}

// Close shuts the fake down and removes the staged parts.
func (s *Server) Close() {
	s.Server.Close()
	s.mu.Lock()
	dir := s.mpDir
	s.mu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func (s *Server) partSize() int64 {
	if s.mpOpts.PartSize > 0 {
		return s.mpOpts.PartSize
	}
	return 16 << 20
}

func (s *Server) urlLifetime() time.Duration {
	if s.mpOpts.URLLifetime > 0 {
		return s.mpOpts.URLLifetime
	}
	return 5 * time.Minute
}

func (s *Server) partsDir(u *mpUpload) (string, error) {
	if s.mpDir == "" {
		d, err := os.MkdirTemp("", "hum-fake-parts-*")
		if err != nil {
			return "", err
		}
		s.mpDir = d
		s.mpKey = make([]byte, 32)
		_, _ = rand.Read(s.mpKey)
	}
	dir := filepath.Join(s.mpDir, u.id)
	return dir, os.MkdirAll(dir, 0o700)
}

func (s *Server) uploadJSON(u *mpUpload) map[string]any {
	m := map[string]any{"upload_id": u.id, "sha256": u.sha, "size": u.size, "state": u.state,
		"part_size": u.partSize, "part_count": u.count, "expires_at": u.expires.UTC().Format(time.RFC3339)}
	if u.state == "verified" || u.state == "attached" {
		m["is_text"] = false
		m["verified_at"] = u.verifiedAt
	}
	if u.state == "void" {
		m["void_reason"] = u.voidReason
		if u.voidReason == "hash_mismatch" {
			m["error"] = map[string]any{"code": apierr.HashMismatch, "message": "the uploaded content was read back and its SHA-256 is not the one declared",
				"next": []string{}, "details": map[string]any{"expected": u.sha, "size": u.size}, "retryable": true}
		}
	}
	return m
}

func (s *Server) stateError(w http.ResponseWriter, u *mpUpload, msg string) {
	d := map[string]any{"upload_id": u.id, "state": u.state, "expires_at": u.expires.UTC().Format(time.RFC3339)}
	if u.voidReason != "" {
		d["void_reason"] = u.voidReason
	}
	s.writeErrorDetails(w, 400, apierr.InvalidArgument, msg, nil, d)
}

// startUpload: POST /drafts/{id}/uploads:start.
func (s *Server) startUpload(w http.ResponseWriter, d *draft, body []byte) {
	var req struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
		Size   *int64 `json:"size"`
	}
	if json.Unmarshal(body, &req) != nil || req.Path == "" || !strings.HasPrefix(req.SHA256, "sha256:") || req.Size == nil {
		s.writeError(w, 400, apierr.InvalidArgument, "path, sha256 and size are required", nil)
		return
	}
	switch {
	case *req.Size <= maxUpload:
		s.writeError(w, 400, apierr.InvalidArgument, "multipart uploads are for files over 100 MB; use PUT", nil)
		return
	case *req.Size > maxMultipart:
		s.writeErrorDetails(w, 413, apierr.TooLarge, "a multipart upload is at most 2 GiB", nil,
			map[string]any{"limit": maxMultipart, "actual": *req.Size})
		return
	case !strings.HasPrefix(req.Path, "/hum/"):
		s.writeError(w, 403, apierr.PathForbidden, "key cannot write "+req.Path, nil)
		return
	case !d.live():
		s.writeError(w, 409, apierr.DraftClosed, "draft is "+d.state, nil)
		return
	case s.mpOpts.Disabled:
		s.writeError(w, 503, apierr.Unavailable, "multipart uploads are not enabled on this server", nil)
		return
	}
	if _, ok := s.staged[d.id][req.SHA256]; ok {
		for _, id := range s.mpOrder {
			if u := s.mp[id]; u.draft == d.id && u.sha == req.SHA256 && u.state == "verified" {
				writeJSON(w, 200, s.uploadJSON(u))
				return
			}
		}
	}
	s.mpNext++
	ps := s.partSize()
	u := &mpUpload{id: fakeID("u_", 9000+s.mpNext), draft: d.id, path: req.Path, sha: req.SHA256, size: *req.Size, partSize: ps,
		count: int((*req.Size + ps - 1) / ps), state: "receiving", expires: time.Now().Add(24 * time.Hour), parts: map[int]int64{}}
	if s.mp == nil {
		s.mp = map[string]*mpUpload{}
	}
	s.mp[u.id] = u
	s.mpOrder = append(s.mpOrder, u.id)
	writeJSON(w, 201, s.uploadJSON(u))
}

// uploadRoute serves …/uploads/{upload}[/sign|/complete] of draft d.
func (s *Server) uploadRoute(w http.ResponseWriter, r *http.Request, d *draft, rest string, body []byte) {
	id, sub, _ := strings.Cut(rest, "/")
	u, ok := s.mp[id]
	if !ok || u.draft != d.id {
		s.writeError(w, 404, apierr.NotFound, "no upload "+id+" in draft "+d.id, nil)
		return
	}
	switch {
	case r.Method == "POST" && sub == "sign":
		s.signParts(w, u, body)
	case r.Method == "POST" && sub == "complete":
		s.completeUpload(w, u)
	case r.Method == "GET" && sub == "":
		s.getUpload(w, u)
	case r.Method == "DELETE" && sub == "":
		if u.state == "attached" {
			s.stateError(w, u, "upload is attached to a revision")
			return
		}
		if u.state != "void" {
			u.state, u.voidReason = "void", "aborted"
			s.dropParts(u)
		}
		w.WriteHeader(204)
	default:
		s.writeError(w, 404, apierr.NotFound, "no route", nil)
	}
}

func (s *Server) dropParts(u *mpUpload) {
	if s.mpDir != "" {
		_ = os.RemoveAll(filepath.Join(s.mpDir, u.id))
	}
	u.parts = map[int]int64{}
}

func (s *Server) partMAC(id string, n int, size int64, exp int64) string {
	m := hmac.New(sha256.New, s.mpKey)
	fmt.Fprintf(m, "%s\n%d\n%d\n%d", id, n, size, exp)
	return hex.EncodeToString(m.Sum(nil))
}

// signParts: POST …/uploads/{upload}/sign.
func (s *Server) signParts(w http.ResponseWriter, u *mpUpload, body []byte) {
	var req struct {
		Parts []int `json:"parts"`
	}
	if json.Unmarshal(body, &req) != nil || len(req.Parts) == 0 || len(req.Parts) > 100 {
		s.writeError(w, 400, apierr.InvalidArgument, "parts must list 1 to 100 part numbers", nil)
		return
	}
	if u.state != "receiving" || time.Now().After(u.expires) {
		s.stateError(w, u, "upload is not receiving")
		return
	}
	if _, err := s.partsDir(u); err != nil {
		s.writeError(w, 500, apierr.Internal, err.Error(), nil)
		return
	}
	out := []any{}
	for _, n := range req.Parts {
		if n < 1 || n > u.count {
			s.writeError(w, 400, apierr.InvalidArgument, fmt.Sprintf("part %d is out of range 1..%d", n, u.count), nil)
			return
		}
		exp := time.Now().Add(s.urlLifetime())
		size := u.partLen(n)
		q := fmt.Sprintf("upload=%s&exp=%d&sig=%s", u.id, exp.UnixNano(), s.partMAC(u.id, n, size, exp.UnixNano()))
		out = append(out, map[string]any{"part": n, "method": "PUT", "url": s.URL + "/_parts/" + strconv.Itoa(n) + "?" + q,
			"headers": map[string]string{"Content-Length": strconv.FormatInt(size, 10)}, "expires_at": exp.UTC().Format(time.RFC3339Nano)})
	}
	writeJSON(w, 200, map[string]any{"parts": out})
}

// servePart takes one part PUT to a signed URL. It does not hold the lock
// while the body streams to disk, so parts go up in parallel.
func (s *Server) servePart(w http.ResponseWriter, r *http.Request, path string) {
	q := r.URL.Query()
	n, _ := strconv.Atoi(strings.TrimPrefix(path, "/_parts/"))
	exp, _ := strconv.ParseInt(q.Get("exp"), 10, 64)
	s.mu.Lock()
	s.requests = append(s.requests, Request{Method: r.Method, Path: path, Query: r.URL.RawQuery})
	if fq := s.failures[r.Method+" "+path]; len(fq) > 0 {
		f := fq[0]
		s.failures[r.Method+" "+path] = fq[1:]
		s.mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		if f.RetryAfter != "" {
			w.Header().Set("Retry-After", f.RetryAfter)
		}
		w.WriteHeader(f.Status)
		_, _ = w.Write([]byte(f.RawBody))
		return
	}
	u, ok := s.mp[q.Get("upload")]
	var dir string
	var want int64
	bad := ""
	switch {
	case r.Method != http.MethodPut || !ok || n < 1 || n > u.count:
		bad = "no such upload or part"
	case !hmac.Equal([]byte(q.Get("sig")), []byte(s.partMAC(u.id, n, u.partLen(n), exp))):
		bad = "forbidden: bad signature"
	case time.Now().UnixNano() > exp:
		bad = "forbidden: Request has expired"
	case u.state != "receiving":
		bad = "no such upload: " + u.state
	default:
		want = u.partLen(n)
		dir = filepath.Join(s.mpDir, u.id)
	}
	s.mu.Unlock()
	switch {
	case strings.HasPrefix(bad, "forbidden"):
		http.Error(w, bad, http.StatusForbidden)
		return
	case bad != "":
		http.Error(w, bad, http.StatusNotFound)
		return
	case r.ContentLength != want:
		http.Error(w, "Content-Length does not match the signed part length", http.StatusBadRequest)
		return
	}
	tmp, err := os.CreateTemp(dir, "part-*")
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	got, err := io.Copy(tmp, r.Body)
	tmp.Close()
	if err != nil || got != want {
		os.Remove(tmp.Name())
		http.Error(w, "incomplete body", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if u.state != "receiving" {
		os.Remove(tmp.Name())
		http.Error(w, "no such upload", http.StatusNotFound)
		return
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, strconv.Itoa(n))); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	u.parts[n] = got
	w.Header().Set("ETag", `"`+strconv.Itoa(n)+`"`)
	w.WriteHeader(200)
}

// completeUpload: POST …/uploads/{upload}/complete.
func (s *Server) completeUpload(w http.ResponseWriter, u *mpUpload) {
	switch u.state {
	case "received", "verified", "attached":
		writeJSON(w, 202, s.uploadJSON(u))
		return
	case "void":
		s.stateError(w, u, "upload is void")
		return
	}
	for _, n := range s.mpLose {
		delete(u.parts, n)
		if s.mpDir != "" {
			os.Remove(filepath.Join(s.mpDir, u.id, strconv.Itoa(n)))
		}
	}
	s.mpLose = nil
	missing := []int{}
	for n := 1; n <= u.count; n++ {
		if _, ok := u.parts[n]; !ok {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		s.writeErrorDetails(w, 422, apierr.BlobMissing, "storage lacks parts of this upload", nil,
			map[string]any{"missing": []any{}, "upload_id": u.id, "missing_parts": missing})
		return
	}
	u.state = "received"
	writeJSON(w, 202, s.uploadJSON(u))
}

// getUpload: GET …/uploads/{upload}. A received upload is read back on
// the GET after VerifyAfterGets of them.
func (s *Server) getUpload(w http.ResponseWriter, u *mpUpload) {
	if u.state == "received" {
		u.gets++
		if u.gets > s.mpOpts.VerifyAfterGets {
			s.readBack(u)
		}
	}
	writeJSON(w, 200, s.uploadJSON(u))
}

// readBack joins the parts and checks size and hash: verified (the
// content is then staged in the draft) or void.
func (s *Server) readBack(u *mpUpload) {
	h := sha256.New()
	var data strings.Builder
	data.Grow(int(u.size))
	for n := 1; n <= u.count; n++ {
		f, err := os.Open(filepath.Join(s.mpDir, u.id, strconv.Itoa(n)))
		if err != nil {
			u.state, u.voidReason = "void", "too_short"
			s.dropParts(u)
			return
		}
		_, _ = io.Copy(io.MultiWriter(h, &data), f)
		f.Close()
	}
	sum := "sha256:" + hex.EncodeToString(h.Sum(nil))
	s.dropParts(u)
	switch {
	case int64(data.Len()) < u.size:
		u.state, u.voidReason = "void", "too_short"
	case int64(data.Len()) > u.size:
		u.state, u.voidReason = "void", "too_long"
	case sum != u.sha || s.mpCorrupt > 0:
		if s.mpCorrupt > 0 {
			s.mpCorrupt--
		}
		u.state, u.voidReason = "void", "hash_mismatch"
	default:
		u.state, u.verifiedAt = "verified", time.Now().UTC().Format(time.RFC3339)
		if s.staged[u.draft] == nil {
			s.staged[u.draft] = map[string]string{}
		}
		s.staged[u.draft][u.sha] = data.String()
	}
}
