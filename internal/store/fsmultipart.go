package store

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// FSStore multipart uploads (proposal 4.4), for single-machine deployments
// and tests. Parts are PUT to Handler with URLs from SignPart; each part is
// written to a temporary file and renamed into place only when its length is
// right. CompleteMultipart streams the parts in order into a temporary file
// next to the target key, syncs it and renames it, then removes the part
// directory.
//
// Layout under Root:
//
//	.hum-multipart/{id}/key            the target key (mtime = initiated)
//	.hum-multipart/{id}/p{00001}-{etag} received part
//	.hum-multipart/{id}.completing-*   a Complete in progress (claimed dir)
//
// Keys starting with ".hum-multipart/" are refused by every FSStore method.
//
// Parts pass through humd's process when Handler is mounted in humd; it
// copies with a fixed buffer, so memory does not grow with part or file size.

var (
	_ MultipartStore = (*FSStore)(nil)
	_ ObjectLister   = (*FSStore)(nil)
)

const (
	fsMultipartDir = ".hum-multipart"
	fsCompleting   = ".completing-"
	fsCopyBuffer   = 256 << 10
)

func (s *FSStore) mpRoot() string { return filepath.Join(s.root, fsMultipartDir) }

func validUploadID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && strings.ToLower(id) == id
}

// mpDir returns the part directory of an open upload for key; ErrNoSuchUpload
// when there is none or it belongs to another key.
func (s *FSStore) mpDir(key, id string) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}
	if !validUploadID(id) {
		return "", fmt.Errorf("%w: %q", ErrNoSuchUpload, id)
	}
	dir := filepath.Join(s.mpRoot(), id)
	b, err := os.ReadFile(filepath.Join(dir, "key"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: %s", ErrNoSuchUpload, id)
	}
	if err != nil {
		return "", fmt.Errorf("store: multipart %s: %w", id, err)
	}
	if string(b) != key {
		// Signed for one key, used for another: as unknown as a bad id.
		return "", fmt.Errorf("%w: %s is not an upload of %s", ErrNoSuchUpload, id, key)
	}
	return dir, nil
}

// CreateMultipart starts an upload for key.
func (s *FSStore) CreateMultipart(ctx context.Context, key string) (string, error) {
	if _, err := s.file(key); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw[:])
	dir := filepath.Join(s.mpRoot(), id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("store: create multipart %s: %w", key, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "key"), []byte(key), 0o644); err != nil {
		os.RemoveAll(dir)
		return "", fmt.Errorf("store: create multipart %s: %w", key, err)
	}
	return id, nil
}

// SignPart returns BaseURL/<key>?uploadId=&partNumber=&len=&exp=&sig= for
// Handler. The signature binds method, key, upload, part number, length and
// expiry under its own domain, so a download signature cannot be used to
// write.
func (s *FSStore) SignPart(ctx context.Context, key, id string, partNumber int, size int64, ttl time.Duration) (SignedPart, error) {
	if s.sign == nil {
		return SignedPart{}, ErrSignUnsupported
	}
	if err := checkPartArgs(partNumber, size, ttl); err != nil {
		return SignedPart{}, err
	}
	if _, err := s.mpDir(key, id); err != nil {
		return SignedPart{}, err
	}
	expires := s.now().Add(ttl)
	exp := strconv.FormatInt(expires.Unix(), 10)
	n, ln := strconv.Itoa(partNumber), strconv.FormatInt(size, 10)
	q := url.Values{"uploadId": {id}, "partNumber": {n}, "len": {ln}, "exp": {exp}, "sig": {s.partMAC(key, id, n, ln, exp)}}
	return SignedPart{
		PartNumber: partNumber,
		Method:     http.MethodPut,
		URL:        strings.TrimRight(s.sign.BaseURL, "/") + "/" + escapeKey(key) + "?" + q.Encode(),
		Header:     http.Header{"Content-Length": {ln}},
		Expires:    time.Unix(expires.Unix(), 0),
	}, nil
}

func checkPartArgs(partNumber int, size int64, ttl time.Duration) error {
	if partNumber < 1 || partNumber > MaxParts {
		return fmt.Errorf("%w: part number %d outside 1..%d", ErrBadParts, partNumber, MaxParts)
	}
	if size < 0 || size > MaxPartSize {
		return fmt.Errorf("%w: part size %d outside 0..%d", ErrBadParts, size, MaxPartSize)
	}
	if ttl < time.Second || ttl > MaxSignTTL {
		return fmt.Errorf("store: sign ttl %s out of range", ttl)
	}
	return nil
}

func (s *FSStore) partMAC(key, id, n, ln, exp string) string {
	m := hmac.New(sha256.New, s.sign.Secret)
	m.Write([]byte("hum-fs-put-part-v1\n" + key + "\n" + id + "\n" + n + "\n" + ln + "\n" + exp))
	return hex.EncodeToString(m.Sum(nil))
}

// servePart handles a signed part PUT (from Handler).
func (s *FSStore) servePart(w http.ResponseWriter, r *http.Request, key string) {
	q := r.URL.Query()
	id, n, ln, exp := q.Get("uploadId"), q.Get("partNumber"), q.Get("len"), q.Get("exp")
	expUnix, err1 := strconv.ParseInt(exp, 10, 64)
	part, err2 := strconv.Atoi(n)
	size, err3 := strconv.ParseInt(ln, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil ||
		!hmac.Equal([]byte(q.Get("sig")), []byte(s.partMAC(key, id, n, ln, exp))) || s.now().Unix() > expUnix {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.ContentLength < 0 {
		http.Error(w, "length required", http.StatusLengthRequired)
		return
	}
	if r.ContentLength != size {
		http.Error(w, "content length does not match the signed part length", http.StatusBadRequest)
		return
	}
	etag, err := s.writePart(r.Context(), key, id, part, size, r.Body)
	switch {
	case errors.Is(err, ErrNoSuchUpload):
		http.Error(w, "no such upload", http.StatusNotFound)
		return
	case errors.Is(err, ErrSizeMismatch):
		http.Error(w, "incomplete body", http.StatusBadRequest)
		return
	case err != nil:
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("ETag", `"`+etag+`"`)
	w.WriteHeader(http.StatusOK)
}

// writePart stores exactly size bytes of body as part n; a resent part
// replaces the earlier one.
func (s *FSStore) writePart(ctx context.Context, key, id string, n int, size int64, body io.Reader) (string, error) {
	dir, err := s.mpDir(key, id)
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrNoSuchUpload, id)
	}
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	h := sha256.New()
	buf := make([]byte, fsCopyBuffer)
	got, err := io.CopyBuffer(io.MultiWriter(tmp, h), ctxReader{ctx, io.LimitReader(body, size+1)}, buf)
	if err != nil {
		return "", fmt.Errorf("store: part %d of %s: %w", n, id, err)
	}
	if got != size {
		return "", fmt.Errorf("%w: part %d of %s: %d bytes, want %d", ErrSizeMismatch, n, id, got, size)
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	etag := hex.EncodeToString(h.Sum(nil)[:16])
	prefix := fmt.Sprintf("p%05d-", n)
	olds, _ := filepath.Glob(filepath.Join(dir, prefix+"*"))
	if err := os.Rename(tmp.Name(), filepath.Join(dir, prefix+etag)); err != nil {
		// The directory went away under us: completed or aborted.
		return "", fmt.Errorf("%w: %s", ErrNoSuchUpload, id)
	}
	ok = true
	for _, o := range olds {
		if filepath.Base(o) != prefix+etag {
			os.Remove(o)
		}
	}
	return etag, nil
}

type fsPart struct {
	Part
	name string
}

// readParts lists the received parts of dir by number. If a part was
// resent and both files are briefly present, the newer one wins.
func readParts(dir string) ([]fsPart, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	byNum := map[int]fsPart{}
	for _, e := range ents {
		name := e.Name()
		if len(name) < 8 || name[0] != 'p' || name[6] != '-' {
			continue
		}
		num, err := strconv.Atoi(name[1:6])
		if err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		p := fsPart{Part{Number: num, Size: info.Size(), ETag: name[7:], Modified: info.ModTime()}, name}
		if old, dup := byNum[num]; !dup || p.Modified.After(old.Modified) {
			byNum[num] = p
		}
	}
	out := make([]fsPart, 0, len(byNum))
	for _, p := range byNum {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

// ListParts lists received parts after marker, up to 1000 per page.
func (s *FSStore) ListParts(ctx context.Context, key, id string, marker int) (PartPage, error) {
	if err := ctx.Err(); err != nil {
		return PartPage{}, err
	}
	dir, err := s.mpDir(key, id)
	if err != nil {
		return PartPage{}, err
	}
	parts, err := readParts(dir)
	if err != nil {
		return PartPage{}, fmt.Errorf("%w: %s", ErrNoSuchUpload, id)
	}
	var page PartPage
	for _, p := range parts {
		if p.Number <= marker {
			continue
		}
		if len(page.Parts) == listPartsPage {
			page.Truncated = true
			break
		}
		page.Parts = append(page.Parts, p.Part)
		page.NextMarker = p.Number
	}
	return page, nil
}

// CompleteMultipart joins the named parts into key. Every part must be
// present with the listed ETag; on any error the upload stays open.
func (s *FSStore) CompleteMultipart(ctx context.Context, key, id string, parts []CompletedPart) error {
	if len(parts) == 0 {
		return fmt.Errorf("%w: no parts", ErrBadParts)
	}
	for i, p := range parts {
		if p.Number < 1 || p.Number > MaxParts || (i > 0 && p.Number <= parts[i-1].Number) {
			return fmt.Errorf("%w: part numbers must ascend within 1..%d", ErrBadParts, MaxParts)
		}
	}
	dir, err := s.mpDir(key, id)
	if err != nil {
		return err
	}
	name, err := s.file(key)
	if err != nil {
		return err
	}
	// Claim the directory: concurrent part PUTs, Aborts and Completes now
	// see no upload.
	claimed := dir + fsCompleting + strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := os.Rename(dir, claimed); err != nil {
		return fmt.Errorf("%w: %s", ErrNoSuchUpload, id)
	}
	done := false
	defer func() {
		if !done {
			// Reopen the upload so the client can fix it.
			_ = os.Rename(claimed, dir)
		}
	}()
	have, err := readParts(claimed)
	if err != nil {
		return fmt.Errorf("store: complete %s: %w", key, err)
	}
	byNum := make(map[int]fsPart, len(have))
	for _, p := range have {
		byNum[p.Number] = p
	}
	files := make([]string, len(parts))
	for i, p := range parts {
		got, ok := byNum[p.Number]
		if !ok || got.ETag != strings.Trim(p.ETag, `"`) {
			return fmt.Errorf("%w: part %d not received with ETag %s", ErrBadParts, p.Number, p.ETag)
		}
		files[i] = filepath.Join(claimed, got.name)
	}
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return fmt.Errorf("store: complete %s: %w", key, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(name), ".put-*")
	if err != nil {
		return fmt.Errorf("store: complete %s: %w", key, err)
	}
	defer func() {
		if !done {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	buf := make([]byte, fsCopyBuffer)
	for _, f := range files {
		if err := appendFile(ctx, tmp, f, buf); err != nil {
			return fmt.Errorf("store: complete %s: %w", key, err)
		}
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("store: complete %s: %w", key, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("store: complete %s: %w", key, err)
	}
	if err := os.Rename(tmp.Name(), name); err != nil {
		return fmt.Errorf("store: complete %s: %w", key, err)
	}
	done = true
	_ = os.RemoveAll(claimed)
	return nil
}

func appendFile(ctx context.Context, dst io.Writer, src string, buf []byte) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.CopyBuffer(dst, ctxReader{ctx, f}, buf)
	return err
}

// AbortMultipart removes the upload's parts (and a Complete that crashed
// half way). ErrNoSuchUpload when nothing was there.
func (s *FSStore) AbortMultipart(ctx context.Context, key, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkKey(key); err != nil {
		return err
	}
	if !validUploadID(id) {
		return fmt.Errorf("%w: %q", ErrNoSuchUpload, id)
	}
	found := false
	if dir, err := s.mpDir(key, id); err == nil {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("store: abort %s: %w", id, err)
		}
		found = true
	} else if !errors.Is(err, ErrNoSuchUpload) {
		return err
	}
	stale, _ := filepath.Glob(filepath.Join(s.mpRoot(), id+fsCompleting+"*"))
	for _, d := range stale {
		if b, err := os.ReadFile(filepath.Join(d, "key")); err == nil && string(b) == key {
			if err := os.RemoveAll(d); err != nil {
				return fmt.Errorf("store: abort %s: %w", id, err)
			}
			found = true
		}
	}
	if !found {
		return fmt.Errorf("%w: %s", ErrNoSuchUpload, id)
	}
	return nil
}

// ListMultipartUploads lists open uploads (and Completes that never
// finished, under their upload id) whose key starts with prefix.
func (s *FSStore) ListMultipartUploads(ctx context.Context, prefix, keyMarker, idMarker string) (UploadPage, error) {
	if err := ctx.Err(); err != nil {
		return UploadPage{}, err
	}
	ents, err := os.ReadDir(s.mpRoot())
	if errors.Is(err, fs.ErrNotExist) {
		return UploadPage{}, nil
	}
	if err != nil {
		return UploadPage{}, fmt.Errorf("store: list uploads: %w", err)
	}
	var all []PendingUpload
	seen := map[string]bool{}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		id, _, _ := strings.Cut(e.Name(), fsCompleting)
		if !validUploadID(id) || seen[id] {
			continue
		}
		kf := filepath.Join(s.mpRoot(), e.Name(), "key")
		b, err := os.ReadFile(kf)
		if err != nil {
			continue
		}
		info, err := os.Stat(kf)
		if err != nil {
			continue
		}
		key := string(b)
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		seen[id] = true
		all = append(all, PendingUpload{Key: key, ID: id, Initiated: info.ModTime()})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Key != all[j].Key {
			return all[i].Key < all[j].Key
		}
		return all[i].ID < all[j].ID
	})
	var page UploadPage
	for _, u := range all {
		if keyMarker != "" && (u.Key < keyMarker || (u.Key == keyMarker && u.ID <= idMarker)) {
			continue
		}
		if len(page.Uploads) == listPartsPage {
			page.Truncated = true
			break
		}
		page.Uploads = append(page.Uploads, u)
		page.NextKeyMarker, page.NextIDMarker = u.Key, u.ID
	}
	return page, nil
}

// ListObjects lists objects under prefix after the key "after", up to 1000
// per page, skipping temporary files and multipart state. It walks the
// directory of the prefix each call, which is fine for the staging area it
// is meant for.
func (s *FSStore) ListObjects(ctx context.Context, prefix, after string) (ObjectPage, error) {
	start := s.root
	if i := strings.LastIndex(prefix, "/"); i > 0 {
		if !ValidKey(prefix[:i]) {
			return ObjectPage{}, fmt.Errorf("%w: prefix %q", ErrBadKey, prefix)
		}
		start = filepath.Join(s.root, filepath.FromSlash(prefix[:i]))
	}
	var keys []ObjectInfo
	err := filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if p == s.mpRoot() {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".put-") || strings.HasPrefix(d.Name(), ".part-") {
			return nil
		}
		rel, err := filepath.Rel(s.root, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if !strings.HasPrefix(key, prefix) || key <= after {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil // removed meanwhile
		}
		keys = append(keys, ObjectInfo{Key: key, Size: info.Size(), Modified: info.ModTime()})
		return nil
	})
	if err != nil {
		return ObjectPage{}, fmt.Errorf("store: list %s: %w", prefix, err)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Key < keys[j].Key })
	var page ObjectPage
	if len(keys) > listPartsPage {
		keys, page.Truncated = keys[:listPartsPage], true
	}
	page.Objects = keys
	if page.Truncated {
		page.Next = keys[len(keys)-1].Key
	}
	return page, nil
}
