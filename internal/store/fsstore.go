package store

import (
	"context"
	"crypto/hmac"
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
	"strconv"
	"strings"
	"time"
)

// FSStore is a core.ObjectStore on a local directory, for development, tests
// and single-machine deployments (4.5: "local directory, for tests"). Keys
// map to files under Root. Writes go to a temporary file in the same
// directory and are renamed into place, so a reader never sees half an
// object.
//
// It is not for multi-instance deployments: every humd instance would need
// the same directory (16.2).
type FSStore struct {
	stagingRoots
	root string
	sign *SignConfig
	now  func() time.Time
}

// SignConfig lets an FSStore hand out signed download URLs that humd serves
// itself with FSStore.Handler (8.3). Without it SignGet returns
// ErrSignUnsupported.
type SignConfig struct {
	// BaseURL is where Handler is mounted, e.g. http://127.0.0.1:8080/_objects.
	BaseURL string
	// Secret keys the HMAC; at least 32 random bytes, kept in deployment
	// config, never in the repo.
	Secret []byte
}

// FSOption configures NewFSStore.
type FSOption func(*FSStore)

// WithSigning enables SignGet and Handler.
func WithSigning(c SignConfig) FSOption {
	return func(s *FSStore) { s.sign = &c }
}

// WithFSClock sets the clock used for signed URL expiry (tests).
func WithFSClock(now func() time.Time) FSOption {
	return func(s *FSStore) { s.now = now }
}

// NewFSStore uses root (created if missing) as the object directory.
func NewFSStore(root string, opts ...FSOption) (*FSStore, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("store: fs root: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("store: fs root: %w", err)
	}
	s := &FSStore{root: abs, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	if s.sign != nil && len(s.sign.Secret) < 16 {
		return nil, errors.New("store: fs signing secret shorter than 16 bytes")
	}
	return s, nil
}

func (s *FSStore) file(key string) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}
	if key == fsMultipartDir || strings.HasPrefix(key, fsMultipartDir+"/") {
		// Multipart state lives there (fsmultipart.go).
		return "", fmt.Errorf("%w: %q is reserved", ErrBadKey, key)
	}
	return filepath.Join(s.root, filepath.FromSlash(key)), nil
}

// Put writes body under key. size is the expected length; a body of another
// length fails with ErrSizeMismatch and leaves no object. A negative size
// means unknown. An existing object is replaced.
func (s *FSStore) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	name, err := s.file(key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("store: put %s: %w", key, err)
	}
	tmp, err := os.CreateTemp(dir, ".put-*")
	if err != nil {
		return fmt.Errorf("store: put %s: %w", key, err)
	}
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	src := body
	if size >= 0 {
		src = io.LimitReader(body, size+1)
	}
	n, err := io.Copy(tmp, ctxReader{ctx, src})
	if err != nil {
		return fmt.Errorf("store: put %s: %w", key, err)
	}
	if size >= 0 && n != size {
		return fmt.Errorf("%w: %s: got at least %d bytes, want %d", ErrSizeMismatch, key, n, size)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("store: put %s: %w", key, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("store: put %s: %w", key, err)
	}
	if err := os.Rename(tmp.Name(), name); err != nil {
		return fmt.Errorf("store: put %s: %w", key, err)
	}
	ok = true
	return nil
}

// Get opens the object; ErrNotFound when there is none.
func (s *FSStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	f, err := s.open(ctx, key)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// GetSized is Get plus the object's length, for LevelRouter's cross-backend
// Copy.
func (s *FSStore) GetSized(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	f, err := s.open(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, fmt.Errorf("store: get %s: %w", key, err)
	}
	return f, st.Size(), nil
}

// GetRange reads [offset, offset+length), cut at the end of the object; an
// offset at or past the end gives an empty body.
func (s *FSStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := checkRange(offset, length); err != nil {
		return nil, err
	}
	f, err := s.open(ctx, key)
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		f.Close()
		return nil, fmt.Errorf("store: get range %s: %w", key, err)
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(f, length), f}, nil
}

func (s *FSStore) open(ctx context.Context, key string) (*os.File, error) {
	name, err := s.file(key)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	if err != nil {
		return nil, fmt.Errorf("store: get %s: %w", key, err)
	}
	if st, err := f.Stat(); err == nil && st.IsDir() {
		f.Close()
		return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return f, nil
}

// Copy copies srcKey to dstKey (staging -> blobs, 7.3 step 3).
func (s *FSStore) Copy(ctx context.Context, srcKey, dstKey string) error {
	if err := checkKey(dstKey); err != nil {
		return err
	}
	f, err := s.open(ctx, srcKey)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("store: copy %s: %w", srcKey, err)
	}
	return s.Put(ctx, dstKey, st.Size(), f)
}

// Delete removes the object; deleting a missing key is not an error (as in
// S3).
func (s *FSStore) Delete(ctx context.Context, key string) error {
	name, err := s.file(key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("store: delete %s: %w", key, err)
	}
	return nil
}

// Exists reports whether an object is stored under key.
func (s *FSStore) Exists(ctx context.Context, key string) (bool, error) {
	f, err := s.open(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	f.Close()
	return true, nil
}

// SignGet returns BaseURL/<key>?exp=<unix>&sig=<hmac> valid for ttl; Handler
// serves it.
func (s *FSStore) SignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if s.sign == nil {
		return "", ErrSignUnsupported
	}
	if err := checkKey(key); err != nil {
		return "", err
	}
	if ttl <= 0 || ttl > MaxSignTTL {
		return "", fmt.Errorf("store: sign ttl %s out of range", ttl)
	}
	exp := strconv.FormatInt(s.now().Add(ttl).Unix(), 10)
	return strings.TrimRight(s.sign.BaseURL, "/") + "/" + escapeKey(key) +
		"?exp=" + exp + "&sig=" + s.mac(key, exp), nil
}

func (s *FSStore) mac(key, exp string) string {
	m := hmac.New(sha256.New, s.sign.Secret)
	m.Write([]byte("hum-fs-get-v1\n" + key + "\n" + exp))
	return hex.EncodeToString(m.Sum(nil))
}

// Handler serves URLs made by SignGet (GET, HEAD) and SignPart (PUT); mount
// it at SignConfig.BaseURL's path with http.StripPrefix. It answers 403 for a
// bad or expired signature and 404 for a missing object or upload, and
// supports Range requests.
func (s *FSStore) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.sign == nil {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPut {
			w.Header().Set("Allow", "GET, HEAD, PUT")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		key, err := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/"))
		if err != nil || !ValidKey(key) {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPut {
			s.servePart(w, r, key)
			return
		}
		exp := r.URL.Query().Get("exp")
		sig := r.URL.Query().Get("sig")
		expUnix, err := strconv.ParseInt(exp, 10, 64)
		if err != nil || !hmac.Equal([]byte(sig), []byte(s.mac(key, exp))) || s.now().Unix() > expUnix {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		f, err := s.open(r.Context(), key)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "private, max-age=0")
		http.ServeContent(w, r, "", st.ModTime(), f)
	})
}

// ctxReader stops a long copy when the context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
