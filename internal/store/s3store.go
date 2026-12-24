package store

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/airingursb/hum/internal/core"
)

var (
	_ core.ObjectStore = (*S3Store)(nil)
	_ SizedGetter      = (*S3Store)(nil)
)

// Values of S3Config.SSE.
const (
	SSES3  = "AES256"  // SSE-S3, keys managed by the service
	SSEKMS = "aws:kms" // SSE-KMS
)

// S3Config configures an S3Store. Keys and secrets come from deployment
// config (environment), never from the repo.
type S3Config struct {
	// Endpoint is the base URL humd talks to, e.g. http://minio:9000 or
	// https://s3.us-east-1.amazonaws.com.
	Endpoint string
	// PublicEndpoint, when set, replaces Endpoint in signed download URLs so
	// clients outside the deployment network can use them (e.g.
	// http://127.0.0.1:9000 under docker compose).
	PublicEndpoint string
	Region         string // default us-east-1 (what MinIO expects)
	Bucket         string
	AccessKeyID    string
	SecretKey      string
	SessionToken   string // optional, for temporary credentials
	// VirtualHost puts the bucket in the host name (bucket.endpoint) instead
	// of the path (endpoint/bucket). MinIO and most self-hosted stores want
	// path style, the default.
	VirtualHost bool
	// SSE asks the server to encrypt objects written by Put and Copy:
	// "" (none, the default; the bucket's own default encryption still
	// applies), "AES256" (SSE-S3) or "aws:kms" (SSE-KMS). Sent as
	// x-amz-server-side-encryption. Reads need nothing extra for either.
	SSE string
	// SSEKMSKeyID is the KMS key for SSE "aws:kms"; empty means the
	// service's default KMS key. Only allowed with SSE "aws:kms".
	SSEKMSKeyID string
	// Client sends the requests; nil means a client with a 60 s
	// response-header timeout.
	Client *http.Client
	// Now is the signing clock (tests); nil means time.Now.
	Now func() time.Time
	// RetryFor bounds how long one call keeps retrying what the store may
	// answer differently next time: 429, 5xx, SlowDown-style codes and
	// broken connections (retryableS3). 0 means DefaultS3RetryFor; < 0
	// sends each request once. Not-found and other 4xx are never retried,
	// and a cancelled context stops the retries.
	RetryFor time.Duration
}

// Retries of object-storage calls (S3Config.RetryFor). The store is often
// shared and throttles, or drops a connection now and then; a read or write
// that fails that way is sent again after a jittered, doubling wait.
const (
	DefaultS3RetryFor = 10 * time.Second
	s3RetryAttempts   = 6
	s3RetryFirstWait  = 100 * time.Millisecond
	s3RetryMaxWait    = 2 * time.Second
	// s3BufferedGet is the largest object Get reads whole inside its
	// retries, so a connection that drops mid-body is retried too; larger
	// objects are streamed and only the request itself is retried.
	s3BufferedGet = 8 << 20
)

// S3Store is a core.ObjectStore on any S3-compatible service (MinIO, AWS S3,
// other vendors' S3 APIs), written on net/http with Signature V4 instead of
// a vendor SDK.
type S3Store struct {
	cfg    S3Config
	base   *url.URL
	public *url.URL
	creds  sigCreds
	client *http.Client
	now    func() time.Time
	// retryFor is cfg.RetryFor resolved; sleep waits between retries
	// (tests replace it).
	retryFor time.Duration
	sleep    func(ctx context.Context, d time.Duration) error
}

// NewS3Store checks cfg and returns a store. It does not contact the server;
// call EnsureBucket or Ping for that.
func NewS3Store(cfg S3Config) (*S3Store, error) {
	if cfg.Bucket == "" || cfg.AccessKeyID == "" || cfg.SecretKey == "" {
		return nil, errors.New("store: s3 bucket, access key and secret key are required")
	}
	switch cfg.SSE {
	case "", SSES3, SSEKMS:
	default:
		return nil, fmt.Errorf("store: s3 sse %q must be empty, %s or %s", cfg.SSE, SSES3, SSEKMS)
	}
	if cfg.SSEKMSKeyID != "" && cfg.SSE != SSEKMS {
		return nil, fmt.Errorf("store: s3 kms key id needs sse %s", SSEKMS)
	}
	base, err := parseEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	public := base
	if cfg.PublicEndpoint != "" {
		if public, err = parseEndpoint(cfg.PublicEndpoint); err != nil {
			return nil, err
		}
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	client := cfg.Client
	if client == nil {
		client = newS3HTTPClient()
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &S3Store{
		cfg:    cfg,
		base:   base,
		public: public,
		creds: sigCreds{
			accessKey:    cfg.AccessKeyID,
			secretKey:    cfg.SecretKey,
			sessionToken: cfg.SessionToken,
			region:       cfg.Region,
		},
		client:   client,
		now:      now,
		retryFor: retryFor(cfg.RetryFor),
		sleep:    sleepCtx,
	}, nil
}

func retryFor(d time.Duration) time.Duration {
	switch {
	case d == 0:
		return DefaultS3RetryFor
	case d < 0:
		return 0
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// retry runs f until it succeeds, fails in a way retrying cannot change,
// s3RetryAttempts are used or the next wait would end past s.retryFor.
func (s *S3Store) retry(ctx context.Context, f func() error) error {
	start := time.Now()
	wait := s3RetryFirstWait
	for attempt := 1; ; attempt++ {
		err := f()
		if err == nil || attempt >= s3RetryAttempts || !retryableS3(ctx, err) {
			return err
		}
		// Full jitter in [wait/2, wait): instances throttled together do
		// not come back together.
		d := wait/2 + time.Duration(rand.Int64N(int64(wait/2)+1))
		if time.Since(start)+d > s.retryFor {
			return err
		}
		if s.sleep(ctx, d) != nil {
			return err
		}
		wait = min(2*wait, s3RetryMaxWait)
	}
}

// retryableS3 reports whether a failed call may succeed when sent again:
// throttling and server errors (429, 5xx, or the codes S3-compatible stores
// use for them) and transport failures (refused or reset connections, a
// body cut short). Not when ctx is done, and never not-found, a size
// mismatch or another 4xx.
func retryableS3(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrNotFound) || errors.Is(err, ErrSizeMismatch) {
		return false
	}
	var se *S3Error
	if errors.As(err, &se) {
		switch se.Code {
		case "SlowDown", "RequestTimeout", "InternalError", "ServiceUnavailable", "Throttling", "ThrottlingException",
			"RequestLimitExceeded", "TooManyRequests", "RequestTimeTooSkewed":
			return true
		}
		return se.StatusCode == http.StatusTooManyRequests || se.StatusCode >= 500
	}
	var ue *url.Error
	var ne net.Error
	return errors.As(err, &ue) || errors.As(err, &ne) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// newS3HTTPClient is the client of an S3Config without Client: its own
// connection pool and a 60 s response-header timeout.
func newS3HTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{Transport: tr}
}

func parseEndpoint(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("store: s3 endpoint %q must be http(s)://host[:port]", s)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery, u.Fragment = "", ""
	return u, nil
}

// objectURL is the URL of key (key "" = the bucket itself) on base.
func (s *S3Store) objectURL(base *url.URL, key string) *url.URL {
	u := *base
	p := u.Path
	if s.cfg.VirtualHost {
		u.Host = s.cfg.Bucket + "." + u.Host
	} else {
		p += "/" + s.cfg.Bucket
	}
	if key != "" {
		p += "/" + key
	}
	if p == "" {
		p = "/"
	}
	u.Path = p
	u.RawPath = escapeKey(p)
	return &u
}

func (s *S3Store) do(ctx context.Context, method, key string, hdr http.Header, body io.Reader, size int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.objectURL(s.base, key).String(), body)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	payload := emptyBodySHA
	if body != nil {
		payload = unsignedBody
		req.ContentLength = size
		if size == 0 {
			req.Body = http.NoBody
		}
	}
	s.creds.signRequest(req, payload, s.now())
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("store: s3 %s %s: %w", method, key, err)
	}
	return resp, nil
}

// Put uploads body (exactly size bytes) under key. A failure worth
// retrying (retryableS3) is retried when body is an io.Seeker (bytes and
// files are), from the offset body was at.
func (s *S3Store) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if size < 0 {
		return errors.New("store: s3 put needs the size")
	}
	if body == nil {
		body = bytes.NewReader(nil)
	}
	seeker, _ := body.(io.Seeker)
	var from int64
	if seeker != nil {
		var err error
		if from, err = seeker.Seek(0, io.SeekCurrent); err != nil {
			seeker = nil
		}
	}
	if seeker == nil {
		return s.putOnce(ctx, key, size, body)
	}
	first := true
	return s.retry(ctx, func() error {
		if !first {
			if _, err := seeker.Seek(from, io.SeekStart); err != nil {
				return fmt.Errorf("store: s3 put %s: rewind body: %w", key, err)
			}
		}
		first = false
		return s.putOnce(ctx, key, size, body)
	})
}

func (s *S3Store) putOnce(ctx context.Context, key string, size int64, body io.Reader) error {
	cr := &countReader{r: io.LimitReader(body, size)}
	hdr := http.Header{"Content-Type": {"application/octet-stream"}}
	s.setSSE(hdr)
	resp, err := s.do(ctx, http.MethodPut, key, hdr, cr, size)
	if err != nil {
		// The body ended before size: the caller's mistake, not the
		// network's. A connection that broke mid-upload stops reading
		// without the body having ended, and is worth another try.
		if cr.eof && cr.n != size && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("%w: %s: read %d of %d bytes: %v", ErrSizeMismatch, key, cr.n, size, err)
		}
		return err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return s3Error(resp, http.MethodPut, key)
	}
	var one [1]byte
	if n, _ := body.Read(one[:]); cr.n != size || n > 0 {
		// Shorter bodies are refused by net/http itself; a longer one was cut
		// at size, so the stored object is not what the caller meant.
		_ = s.Delete(ctx, key)
		return fmt.Errorf("%w: %s: body is not %d bytes", ErrSizeMismatch, key, size)
	}
	return nil
}

// Get downloads the object; ErrNotFound when there is none. Objects up to
// s3BufferedGet are read whole before Get returns, so a connection lost
// mid-body is retried like a failed request.
func (s *S3Store) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	rc, _, err := s.getRetried(ctx, key)
	return rc, err
}

// getRetried is Get and GetSized: the request is retried (retryableS3) and,
// for an object of known length up to s3BufferedGet, so is reading its body.
func (s *S3Store) getRetried(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := checkKey(key); err != nil {
		return nil, 0, err
	}
	var (
		body io.ReadCloser
		size int64
	)
	err := s.retry(ctx, func() error {
		resp, err := s.get(ctx, key)
		if err != nil {
			return err
		}
		if resp.ContentLength < 0 || resp.ContentLength > s3BufferedGet {
			body, size = resp.Body, resp.ContentLength
			return nil
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err == nil && int64(len(b)) != resp.ContentLength {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return fmt.Errorf("store: s3 GET %s: read body: %w", key, err)
		}
		body, size = io.NopCloser(bytes.NewReader(b)), int64(len(b))
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return body, size, nil
}

func (s *S3Store) get(ctx context.Context, key string) (*http.Response, error) {
	resp, err := s.do(ctx, http.MethodGet, key, nil, nil, 0)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer drain(resp)
		return nil, s3Error(resp, http.MethodGet, key)
	}
	return resp, nil
}

// GetSized is Get plus the object's length from Content-Length, for
// LevelRouter's cross-backend Copy.
func (s *S3Store) GetSized(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	rc, size, err := s.getRetried(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	if size < 0 {
		rc.Close()
		return nil, 0, fmt.Errorf("store: s3 get %s: no Content-Length", key)
	}
	return rc, size, nil
}

// GetRange reads [offset, offset+length), cut at the end of the object; an
// offset at or past the end gives an empty body.
func (s *S3Store) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	if err := checkRange(offset, length); err != nil {
		return nil, err
	}
	if length == 0 {
		// A zero-length Range cannot be written; still report a missing key.
		ok, err := s.Exists(ctx, key)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return emptyBody{}, nil
	}
	hdr := http.Header{"Range": {"bytes=" + strconv.FormatInt(offset, 10) + "-" + strconv.FormatInt(offset+length-1, 10)}}
	var out io.ReadCloser
	err := s.retry(ctx, func() error {
		resp, err := s.do(ctx, http.MethodGet, key, hdr, nil, 0)
		if err != nil {
			return err
		}
		switch resp.StatusCode {
		case http.StatusPartialContent:
			out = resp.Body
			return nil
		case http.StatusOK:
			// Server ignored Range: skip and cut ourselves.
			if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil && !errors.Is(err, io.EOF) {
				resp.Body.Close()
				return err
			}
			out = struct {
				io.Reader
				io.Closer
			}{io.LimitReader(resp.Body, length), resp.Body}
			return nil
		case http.StatusRequestedRangeNotSatisfiable:
			drain(resp)
			out = emptyBody{}
			return nil
		}
		defer drain(resp)
		return s3Error(resp, http.MethodGet, key)
	})
	return out, err
}

// Copy is a server-side copy (CopyObject); objects up to 5 GB, which covers
// hum's 2 GB file limit.
func (s *S3Store) Copy(ctx context.Context, srcKey, dstKey string) error {
	return s.copyFrom(ctx, s.cfg.Bucket, srcKey, dstKey)
}

// copyFrom copies srcBucket/srcKey to dstKey in s's bucket on the server.
// The new object gets s's SSE setting, whatever the source had. The
// credentials must be able to read srcBucket.
func (s *S3Store) copyFrom(ctx context.Context, srcBucket, srcKey, dstKey string) error {
	if err := checkKey(srcKey); err != nil {
		return err
	}
	if err := checkKey(dstKey); err != nil {
		return err
	}
	hdr := http.Header{"X-Amz-Copy-Source": {escapeKey("/" + srcBucket + "/" + srcKey)}}
	s.setSSE(hdr)
	return s.retry(ctx, func() error {
		resp, err := s.do(ctx, http.MethodPut, dstKey, hdr, nil, 0)
		if err != nil {
			return err
		}
		defer drain(resp)
		if resp.StatusCode != http.StatusOK {
			return s3Error(resp, "COPY", srcKey)
		}
		// CopyObject can answer 200 and report the failure in the body.
		b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil {
			return fmt.Errorf("store: s3 copy %s: %w", srcKey, err)
		}
		if bytes.Contains(b, []byte("<Error>")) {
			return parseS3Error(b, resp.StatusCode, "COPY", srcKey)
		}
		return nil
	})
}

// setSSE adds the server-side encryption headers of cfg.SSE to a write.
func (s *S3Store) setSSE(hdr http.Header) {
	if s.cfg.SSE == "" {
		return
	}
	hdr.Set("X-Amz-Server-Side-Encryption", s.cfg.SSE)
	if s.cfg.SSEKMSKeyID != "" {
		hdr.Set("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id", s.cfg.SSEKMSKeyID)
	}
}

// sameService reports whether o talks to the same server with the same
// credentials, so a server-side copy between the two buckets can work.
func (s *S3Store) sameService(o *S3Store) bool {
	return s.base.String() == o.base.String() && s.cfg.VirtualHost == o.cfg.VirtualHost &&
		s.creds == o.creds
}

// Bucket is the bucket the store writes to.
func (s *S3Store) Bucket() string { return s.cfg.Bucket }

// Delete removes the object; a missing key is not an error.
func (s *S3Store) Delete(ctx context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	return s.retry(ctx, func() error {
		resp, err := s.do(ctx, http.MethodDelete, key, nil, nil, 0)
		if err != nil {
			return err
		}
		defer drain(resp)
		switch resp.StatusCode {
		case http.StatusNoContent, http.StatusOK, http.StatusNotFound:
			return nil
		}
		return s3Error(resp, http.MethodDelete, key)
	})
}

// Exists is a HEAD request.
func (s *S3Store) Exists(ctx context.Context, key string) (bool, error) {
	if err := checkKey(key); err != nil {
		return false, err
	}
	var found bool
	err := s.retry(ctx, func() error {
		resp, err := s.do(ctx, http.MethodHead, key, nil, nil, 0)
		if err != nil {
			return err
		}
		defer drain(resp)
		switch resp.StatusCode {
		case http.StatusOK:
			found = true
			return nil
		case http.StatusNotFound:
			found = false
			return nil
		}
		return s3Error(resp, http.MethodHead, key)
	})
	return found, err
}

// SignGet returns a presigned GET URL on PublicEndpoint (or Endpoint) valid
// for ttl. It does not check that the object exists.
func (s *S3Store) SignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}
	if ttl < time.Second || ttl > MaxSignTTL {
		return "", fmt.Errorf("store: sign ttl %s out of range", ttl)
	}
	return s.creds.presign(http.MethodGet, s.objectURL(s.public, key), ttl, s.now()), nil
}

// EnsureBucket creates the bucket when it does not exist (development and
// docker compose; production buckets are made by the deployer).
func (s *S3Store) EnsureBucket(ctx context.Context) error {
	resp, err := s.do(ctx, http.MethodHead, "", nil, nil, 0)
	if err != nil {
		return err
	}
	drain(resp)
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("store: s3 head bucket %s: HTTP %d", s.cfg.Bucket, resp.StatusCode)
	}
	var body io.Reader = bytes.NewReader(nil)
	var size int64
	if s.cfg.Region != "us-east-1" {
		b := []byte(`<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>` +
			s.cfg.Region + `</LocationConstraint></CreateBucketConfiguration>`)
		body, size = bytes.NewReader(b), int64(len(b))
	}
	resp, err = s.do(ctx, http.MethodPut, "", nil, body, size)
	if err != nil {
		return err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return s3Error(resp, "CREATE BUCKET", s.cfg.Bucket)
	}
	return nil
}

// Ping is the object storage part of GET /readyz: HEAD on the bucket.
func (s *S3Store) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, err := s.do(ctx, http.MethodHead, "", nil, nil, 0)
	if err != nil {
		return err
	}
	drain(resp)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("store: s3 bucket %s: HTTP %d", s.cfg.Bucket, resp.StatusCode)
	}
	return nil
}

// S3Error is a non-success answer from the object store.
type S3Error struct {
	Op, Key    string
	StatusCode int
	Code       string // S3 error code, e.g. AccessDenied
	Message    string
}

func (e *S3Error) Error() string {
	return fmt.Sprintf("store: s3 %s %s: HTTP %d %s %s", e.Op, e.Key, e.StatusCode, e.Code, e.Message)
}

// Unwrap maps not-found answers to ErrNotFound.
func (e *S3Error) Unwrap() error {
	if e.StatusCode == http.StatusNotFound || e.Code == "NoSuchKey" {
		return ErrNotFound
	}
	return nil
}

func s3Error(resp *http.Response, op, key string) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return parseS3Error(b, resp.StatusCode, op, key)
}

func parseS3Error(b []byte, status int, op, key string) error {
	var x struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	_ = xml.Unmarshal(b, &x)
	return &S3Error{Op: op, Key: key, StatusCode: status, Code: x.Code, Message: x.Message}
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

type countReader struct {
	r   io.Reader
	n   int64
	eof bool // the reader said io.EOF
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if errors.Is(err, io.EOF) {
		c.eof = true
	}
	return n, err
}
