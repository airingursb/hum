package store

import (
	"context"
	"crypto/hmac"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeS3 is a path-style, single-bucket S3 subset for tests: PUT (and
// CopyObject), GET with Range, HEAD, DELETE, HEAD/PUT bucket. It checks the
// Signature V4 header or presigned query on every request by rebuilding the
// canonical request from what arrived on the wire.
type fakeS3 struct {
	t      *testing.T
	bucket string
	creds  sigCreds
	now    func() time.Time

	mu      sync.Mutex
	objects map[string][]byte
	hasBkt  bool
	// ignoreRange makes GET answer 200 with the whole object, as some
	// S3-compatible servers do.
	ignoreRange bool
	// copyErrorIn200 makes CopyObject answer 200 with an <Error> body.
	copyErrorIn200 bool

	// Multipart uploads (s3multipart_test.go).
	uploads  map[string]*fakeUpload
	modified map[string]time.Time
	nextID   int
	// minPart, when set, makes Complete refuse non-last parts shorter
	// than this (EntityTooSmall), as real S3 does at 5 MiB.
	minPart int
	// extra holds the objects of further buckets (always present); add a
	// bucket with addBucket.
	extra map[string]map[string][]byte
	// sse is the x-amz-server-side-encryption header (and "|" + KMS key id
	// when given) of the last write of "bucket/key".
	sse map[string]string
	// copies counts server-side CopyObject calls.
	copies int
}

func (f *fakeS3) addBucket(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.extra == nil {
		f.extra = map[string]map[string][]byte{}
	}
	f.extra[name] = map[string][]byte{}
}

func (f *fakeS3) bucketObjects(name string) map[string][]byte {
	if name == f.bucket {
		return f.objects
	}
	return f.extra[name]
}

func (f *fakeS3) recordSSE(r *http.Request, bucket, key string) {
	if f.sse == nil {
		f.sse = map[string]string{}
	}
	v := r.Header.Get("X-Amz-Server-Side-Encryption")
	if id := r.Header.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"); id != "" {
		v += "|" + id
	}
	f.sse[bucket+"/"+key] = v
}

func newFakeS3(t *testing.T) (*fakeS3, *httptest.Server) {
	f := &fakeS3{
		t:        t,
		bucket:   "hum-test",
		creds:    sigCreds{accessKey: "test-access", secretKey: "test-secret-key", region: "us-east-1"},
		now:      time.Now,
		objects:  map[string][]byte{},
		hasBkt:   true,
		uploads:  map[string]*fakeUpload{},
		modified: map[string]time.Time{},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !f.authorised(r) {
		f.fail(w, 403, "SignatureDoesNotMatch")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	objs := f.bucketObjects(bucket)
	if objs == nil {
		f.fail(w, 404, "NoSuchBucket")
		return
	}
	if f.serveMultipart(w, r, key) {
		return
	}
	if key == "" {
		switch r.Method {
		case http.MethodHead:
			if !f.hasBkt {
				w.WriteHeader(404)
			}
		case http.MethodPut:
			f.hasBkt = true
		default:
			f.fail(w, 405, "MethodNotAllowed")
		}
		return
	}
	switch r.Method {
	case http.MethodPut:
		if src := r.Header.Get("X-Amz-Copy-Source"); src != "" {
			src, _ = url.PathUnescape(src)
			srcBucket, srcKey, _ := strings.Cut(strings.TrimPrefix(src, "/"), "/")
			b, ok := f.bucketObjects(srcBucket)[srcKey]
			if !ok {
				f.fail(w, 404, "NoSuchKey")
				return
			}
			if f.copyErrorIn200 {
				w.WriteHeader(200)
				fmt.Fprint(w, `<?xml version="1.0"?><Error><Code>InternalError</Code><Message>copy failed</Message></Error>`)
				return
			}
			objs[key] = append([]byte(nil), b...)
			f.copies++
			f.recordSSE(r, bucket, key)
			f.modified[key] = f.now()
			fmt.Fprint(w, `<CopyObjectResult><ETag>"x"</ETag></CopyObjectResult>`)
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil || int64(len(b)) != r.ContentLength {
			f.fail(w, 400, "IncompleteBody")
			return
		}
		objs[key] = b
		f.recordSSE(r, bucket, key)
		f.modified[key] = f.now()
	case http.MethodGet, http.MethodHead:
		b, ok := objs[key]
		if !ok {
			f.fail(w, 404, "NoSuchKey")
			return
		}
		if rg := r.Header.Get("Range"); rg != "" && !f.ignoreRange {
			var from, to int64
			if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &from, &to); err != nil {
				f.fail(w, 400, "InvalidRange")
				return
			}
			if from >= int64(len(b)) {
				f.fail(w, 416, "InvalidRange")
				return
			}
			if to >= int64(len(b)) {
				to = int64(len(b)) - 1
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(b)))
			w.WriteHeader(206)
			_, _ = w.Write(b[from : to+1])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	case http.MethodDelete:
		delete(objs, key)
		delete(f.modified, key)
		w.WriteHeader(204)
	default:
		f.fail(w, 405, "MethodNotAllowed")
	}
}

func (f *fakeS3) fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0"?><Error><Code>%s</Code><Message>fake</Message></Error>`, code)
}

// authorised recomputes the signature the way a server sees the request.
func (f *fakeS3) authorised(r *http.Request) bool {
	q := r.URL.Query()
	if sig := q.Get("X-Amz-Signature"); sig != "" {
		t, err := time.Parse(amzDateFormat, q.Get("X-Amz-Date"))
		if err != nil {
			return false
		}
		exp, _ := strconv.Atoi(q.Get("X-Amz-Expires"))
		if f.now().After(t.Add(time.Duration(exp) * time.Second)) {
			return false
		}
		q.Del("X-Amz-Signature")
		signed := q.Get("X-Amz-SignedHeaders")
		var ch strings.Builder
		for _, h := range strings.Split(signed, ";") {
			v := r.Header.Get(h)
			switch h {
			case "host":
				v = r.Host
			case "content-length":
				// net/http moves Content-Length out of the header map.
				v = strconv.FormatInt(r.ContentLength, 10)
			}
			ch.WriteString(h + ":" + v + "\n")
		}
		canonical := strings.Join([]string{r.Method, canonicalURI(r.URL), canonicalQuery(q),
			ch.String(), signed, unsignedBody}, "\n")
		return hmac.Equal([]byte(sig), []byte(f.creds.signature(t, f.creds.scope(t), canonical)))
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, sigAlgorithm+" ") {
		return false
	}
	parts := map[string]string{}
	for _, p := range strings.Split(strings.TrimPrefix(auth, sigAlgorithm+" "), ", ") {
		k, v, _ := strings.Cut(p, "=")
		parts[k] = v
	}
	t, err := time.Parse(amzDateFormat, r.Header.Get(hdrAmzDate))
	if err != nil || parts["Credential"] != f.creds.accessKey+"/"+f.creds.scope(t) {
		return false
	}
	var ch strings.Builder
	for _, h := range strings.Split(parts["SignedHeaders"], ";") {
		v := r.Header.Get(h)
		if h == "host" {
			v = r.Host
		}
		ch.WriteString(h + ":" + strings.Join(strings.Fields(v), " ") + "\n")
	}
	for _, must := range []string{"host", "x-amz-date", "x-amz-content-sha256"} {
		if !strings.Contains(";"+parts["SignedHeaders"]+";", ";"+must+";") {
			return false
		}
	}
	canonical := strings.Join([]string{r.Method, canonicalURI(r.URL), canonicalQuery(r.URL.Query()),
		ch.String(), parts["SignedHeaders"], r.Header.Get(hdrContentSHA)}, "\n")
	return hmac.Equal([]byte(parts["Signature"]), []byte(f.creds.signature(t, f.creds.scope(t), canonical)))
}

func newFakeS3Store(t *testing.T, f *fakeS3, srv *httptest.Server) *S3Store {
	t.Helper()
	s, err := NewS3Store(S3Config{
		Endpoint:    srv.URL,
		Bucket:      f.bucket,
		AccessKeyID: f.creds.accessKey,
		SecretKey:   f.creds.secretKey,
		Now:         f.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestS3StoreContractFake(t *testing.T) {
	f, srv := newFakeS3(t)
	objectStoreContract(t, newFakeS3Store(t, f, srv), httpFetch(t))
}

func TestS3StoreFakeQuirks(t *testing.T) {
	ctx := context.Background()
	f, srv := newFakeS3(t)
	s := newFakeS3Store(t, f, srv)
	if err := s.Put(ctx, "staging/d_1/u_1", 10, strings.NewReader("0123456789")); err != nil {
		t.Fatal(err)
	}

	f.ignoreRange = true
	if got := mustRead(t)(s.GetRange(ctx, "staging/d_1/u_1", 3, 4)); string(got) != "3456" {
		t.Fatalf("range when server ignores Range = %q", got)
	}
	f.ignoreRange = false

	f.copyErrorIn200 = true
	if err := s.Copy(ctx, "staging/d_1/u_1", "blobs/l1/aa/bb/x"); err == nil {
		t.Fatal("copy error inside a 200 answer was ignored")
	}
	f.copyErrorIn200 = false

	// A wrong secret is refused.
	bad, _ := NewS3Store(S3Config{Endpoint: srv.URL, Bucket: f.bucket, AccessKeyID: f.creds.accessKey, SecretKey: "wrong"})
	if _, err := bad.Exists(ctx, "staging/d_1/u_1"); err == nil {
		t.Fatal("wrong secret accepted")
	}

	// Presigned URLs expire.
	u, err := s.SignGet(ctx, "staging/d_1/u_1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	f.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if st, _ := httpFetch(t)(u); st != http.StatusForbidden {
		t.Fatalf("expired presigned URL = %d", st)
	}
	f.now = time.Now

	// EnsureBucket creates a missing bucket.
	f.hasBkt = false
	if err := s.Ping(ctx); err == nil {
		t.Fatal("Ping on missing bucket succeeded")
	}
	if err := s.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestS3StorePublicEndpoint(t *testing.T) {
	s, err := NewS3Store(S3Config{
		Endpoint: "http://minio:9000", PublicEndpoint: "https://files.example.test",
		Bucket: "b", AccessKeyID: "a", SecretKey: "s",
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.SignGet(context.Background(), "blobs/l1/aa/bb/x.zst", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u, "https://files.example.test/b/blobs/l1/aa/bb/x.zst?") {
		t.Fatalf("signed URL = %s", u)
	}
	vh, _ := NewS3Store(S3Config{Endpoint: "https://s3.example.test", Bucket: "b", AccessKeyID: "a", SecretKey: "s", VirtualHost: true})
	if u, _ := vh.SignGet(context.Background(), "k", time.Minute); !strings.HasPrefix(u, "https://b.s3.example.test/k?") {
		t.Fatalf("virtual-host URL = %s", u)
	}
}

// TestS3StoreLive runs the contract against a real S3-compatible server
// (MinIO) when HUM_TEST_S3_ENDPOINT, HUM_TEST_S3_BUCKET,
// HUM_TEST_S3_ACCESS_KEY and HUM_TEST_S3_SECRET_KEY are set. The bucket is
// created if missing; objects are left in it.
func TestS3StoreLive(t *testing.T) {
	endpoint := os.Getenv("HUM_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("HUM_TEST_S3_ENDPOINT not set")
	}
	s, err := NewS3Store(S3Config{
		Endpoint:    endpoint,
		Region:      os.Getenv("HUM_TEST_S3_REGION"),
		Bucket:      os.Getenv("HUM_TEST_S3_BUCKET"),
		AccessKeyID: os.Getenv("HUM_TEST_S3_ACCESS_KEY"),
		SecretKey:   os.Getenv("HUM_TEST_S3_SECRET_KEY"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureBucket(context.Background()); err != nil {
		t.Fatal(err)
	}
	objectStoreContract(t, s, httpFetch(t))
}
