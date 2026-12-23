package client_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// Multipart uploads of UploadFile (multipart.go) against the fake, which
// stages parts on disk. Content is generated, never held in memory by the
// test.

// bigSize is a little over the PUT limit: 13 parts of 8 MiB.
const bigSize = client.MaxUploadSize + 3<<20 + 123

// pattern is generated content of size bytes; seed changes all of it.
type pattern struct {
	size  int64
	block []byte
	seed  atomic.Int64
}

func newPattern(size int64) *pattern {
	p := &pattern{size: size, block: make([]byte, 65521)}
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range p.block {
		p.block[i] = byte(rng.Uint32())
	}
	return p
}

func (p *pattern) ReadAt(b []byte, off int64) (int, error) {
	if off >= p.size {
		return 0, io.EOF
	}
	n := int(min(int64(len(b)), p.size-off))
	shift := p.seed.Load()
	for i := 0; i < n; {
		at := int((off + int64(i) + shift) % int64(len(p.block)))
		i += copy(b[i:n], p.block[at:])
	}
	if n < len(b) {
		return n, io.EOF
	}
	return n, nil
}

func (p *pattern) blob(t *testing.T) string {
	t.Helper()
	b, n, err := client.HashContent(io.NewSectionReader(p, 0, p.size))
	if err != nil || n != p.size {
		t.Fatal(err, n)
	}
	return b
}

func multipartEnv(t *testing.T) (*clienttest.Server, *client.Client, string) {
	t.Helper()
	srv, c, id := uploadEnv(t)
	srv.SetMultipart(clienttest.MultipartOptions{PartSize: 8 << 20})
	return srv, c, id
}

// mpRoutes lists the requests after the first n as "METHOD path" with the
// draft prefix cut, part PUTs as "PUT part N".
func mpRoutes(srv *clienttest.Server, id string, n int) []string {
	var out []string
	for _, r := range srv.Requests()[n:] {
		p := strings.TrimPrefix(r.Path, "/drafts/"+id)
		if strings.HasPrefix(p, "/_parts/") {
			p = "part " + strings.TrimPrefix(p, "/_parts/")
		} else if i := strings.Index(p, "/u_"); i >= 0 {
			p = p[:i] + "/{u}" + p[i+len("/u_01JFR5")+20:]
		}
		out = append(out, r.Method+" "+p)
	}
	return out
}

func requestsTo(srv *clienttest.Server, method, suffix string) []clienttest.Request {
	var out []clienttest.Request
	for _, r := range srv.Requests() {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			out = append(out, r)
		}
	}
	return out
}

// gate holds the first n part PUTs until all n are in flight, so a test
// sees them run at once, and records the most in flight.
type gate struct {
	n        int32
	inFlight atomic.Int32
	most     atomic.Int32
	arrived  chan struct{}
	once     sync.Once
	count    atomic.Int32
	auth     atomic.Int32 // part PUTs that carried an Authorization header
}

func (g *gate) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.Contains(r.URL.Path, "/_parts/") {
		return http.DefaultTransport.RoundTrip(r)
	}
	if r.Header.Get("Authorization") != "" {
		g.auth.Add(1)
	}
	cur := g.inFlight.Add(1)
	defer g.inFlight.Add(-1)
	for {
		m := g.most.Load()
		if cur <= m || g.most.CompareAndSwap(m, cur) {
			break
		}
	}
	if g.count.Add(1) == g.n {
		g.once.Do(func() { close(g.arrived) })
	}
	if g.count.Load() <= g.n {
		select {
		case <-g.arrived:
		case <-time.After(5 * time.Second):
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestUploadFileMultipart(t *testing.T) {
	srv, c, id := multipartEnv(t)
	g := &gate{n: client.DefaultUploadConcurrency, arrived: make(chan struct{})}
	c.HTTP = &http.Client{Transport: g}
	var progress []client.UploadProgress
	c.Progress = func(p client.UploadProgress) { progress = append(progress, p) }
	ctx := context.Background()
	p := newPattern(bigSize)
	blob := p.blob(t)

	up, err := c.UploadFile(ctx, id, "/hum/big.bin", p, bigSize)
	if err != nil {
		t.Fatal(err)
	}
	if !up.Multipart || up.Skipped || up.SHA256 != blob || up.Upload == nil || up.Upload.State != "verified" || up.Upload.PartCount != 13 {
		t.Fatalf("upload: %+v %+v", up, up.Upload)
	}
	want := []string{"POST /uploads:check", "POST /uploads:start", "POST /uploads/{u}/sign"}
	for range 13 {
		want = append(want, "PUT part")
	}
	want = append(want, "POST /uploads/{u}/complete", "GET /uploads/{u}")
	got := mpRoutes(srv, id, 1)
	for i := range got {
		if strings.HasPrefix(got[i], "PUT part ") {
			got[i] = "PUT part"
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("requests:\n%v\nwant\n%v", got, want)
	}
	start := requestsTo(srv, "POST", "/uploads:start")[0]
	complete := requestsTo(srv, "POST", "/complete")[0]
	if start.IdempotencyKey == "" || complete.IdempotencyKey == "" || complete.IdempotencyKey == start.IdempotencyKey ||
		!strings.Contains(start.Body, `"size":`+jsonInt(bigSize)) || !strings.Contains(start.Body, `"path":"/hum/big.bin"`) {
		t.Fatalf("start %+v complete %+v", start, complete)
	}
	var signed struct{ Parts []int }
	if err := json.Unmarshal([]byte(requestsTo(srv, "POST", "/sign")[0].Body), &signed); err != nil || len(signed.Parts) != 13 {
		t.Fatalf("sign body: %v %v", signed, err)
	}
	if g.most.Load() != client.DefaultUploadConcurrency {
		t.Fatalf("at most %d parts in flight, want %d", g.most.Load(), client.DefaultUploadConcurrency)
	}
	if g.auth.Load() != 0 {
		t.Fatal("part PUTs carried the access key")
	}
	ups := srv.MultipartUploads()
	if len(ups) != 1 || ups[0].State != "verified" || ups[0].SHA256 != blob {
		t.Fatalf("fake uploads: %+v", ups)
	}
	if staged, ok := srv.Staged(id)[blob]; !ok || int64(len(staged)) != bigSize || clienttest.Blob(staged) != blob {
		t.Fatal("content not staged as sent")
	}
	last := progress[len(progress)-1]
	if last.Phase != "done" || last.Sent != bigSize || last.Total != bigSize || last.Parts != 13 || last.PartCount != 13 ||
		!slices.ContainsFunc(progress, func(p client.UploadProgress) bool { return p.Phase == "verifying" }) {
		t.Fatalf("progress: %+v", progress)
	}

	// The verified content is named by new_blob like a PUT's.
	res, err := c.WriteChangesAfterUpload(ctx, id, client.ChangesRequest{ExpectedRev: 0, Message: "big",
		Changes: []client.Change{{Path: "/hum/big.bin", Op: "add", NewBlob: blob}}}, "", up, p)
	if err != nil || res.Rev != 1 {
		t.Fatalf("changes: %v %+v", err, res)
	}
	// Writing it again skips the upload: uploads:check says the draft has it.
	again, err := c.UploadFile(ctx, id, "/hum/big.bin", p, bigSize)
	if err != nil || !again.Skipped || len(srv.MultipartUploads()) != 1 {
		t.Fatalf("again: %v %+v", err, again)
	}
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

// A part whose URL storage refuses with 403 (how S3 says "Request has
// expired") is signed again and sent again; the others are not.
func TestUploadFileMultipartSignsAgain(t *testing.T) {
	srv, c, id := multipartEnv(t)
	srv.Fail("PUT /_parts/2", clienttest.Failure{Status: 403, RawBody: "<Error><Code>AccessDenied</Code><Message>Request has expired</Message></Error>"})
	p := newPattern(bigSize)
	up, err := c.UploadFile(context.Background(), id, "/hum/big.bin", p, bigSize)
	if err != nil || up.Upload.State != "verified" {
		t.Fatalf("%v %+v", err, up)
	}
	signs := requestsTo(srv, "POST", "/sign")
	if len(signs) != 2 || signs[1].Body != `{"parts":[2]}`+"\n" && signs[1].Body != `{"parts":[2]}` {
		t.Fatalf("signs: %+v", signs)
	}
	if n := len(requestsTo(srv, "PUT", "/_parts/2")); n != 2 {
		t.Fatalf("part 2 sent %d times", n)
	}
	if n := len(requestsTo(srv, "PUT", "/_parts/3")); n != 1 {
		t.Fatalf("part 3 sent %d times", n)
	}
}

// URLs that run out before they can be used are signed again a few times,
// then the upload stops and is given up.
func TestUploadFileMultipartURLsTooShort(t *testing.T) {
	srv, c, id := multipartEnv(t)
	srv.SetMultipart(clienttest.MultipartOptions{PartSize: 8 << 20, URLLifetime: 2 * time.Second})
	_, err := c.UploadFile(context.Background(), id, "/hum/big.bin", newPattern(bigSize), bigSize)
	ce, ok := client.AsError(err)
	if !ok || !ce.Local || ce.Code != apierr.Unavailable || !strings.Contains(ce.Message, "new URL") {
		t.Fatalf("got %v", err)
	}
	if n := len(requestsTo(srv, "PUT", "")); n != 0 {
		t.Fatalf("%d parts sent with URLs about to run out", n)
	}
	if ups := srv.MultipartUploads(); ups[0].State != "void" || ups[0].VoidReason != "aborted" {
		t.Fatalf("not given up: %+v", ups)
	}
	if len(requestsTo(srv, "DELETE", "")) != 1 {
		t.Fatal("no DELETE")
	}
}

// complete's BLOB_MISSING names parts storage lost: they are sent again and
// complete runs again with a key derived from the first, whose answer is
// stored (D21).
func TestUploadFileMultipartMissingParts(t *testing.T) {
	srv, c, id := multipartEnv(t)
	srv.LoseParts(3, 11)
	up, err := c.UploadFile(context.Background(), id, "/hum/big.bin", newPattern(bigSize), bigSize)
	if err != nil || up.Upload.State != "verified" {
		t.Fatalf("%v %+v", err, up)
	}
	completes := requestsTo(srv, "POST", "/complete")
	if len(completes) != 2 || completes[1].IdempotencyKey != client.RetryKey(completes[0].IdempotencyKey) {
		t.Fatalf("completes: %+v", completes)
	}
	signs := requestsTo(srv, "POST", "/sign")
	if len(signs) != 2 || strings.TrimSpace(signs[1].Body) != `{"parts":[3,11]}` {
		t.Fatalf("signs: %+v", signs)
	}
	if len(requestsTo(srv, "PUT", "/_parts/3")) != 2 || len(requestsTo(srv, "PUT", "/_parts/4")) != 1 {
		t.Fatal("wrong parts sent again")
	}
}

// 5xx and 429 from storage are retried on the same URL with backoff.
func TestUploadFileMultipartPartRetries(t *testing.T) {
	srv, c, id := multipartEnv(t)
	srv.Fail("PUT /_parts/4", clienttest.Failure{Status: 503}, clienttest.Failure{Status: 429, RetryAfter: "2"})
	var waits []time.Duration
	var mu sync.Mutex
	c.Sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		waits = append(waits, d)
		mu.Unlock()
		return nil
	}
	up, err := c.UploadFile(context.Background(), id, "/hum/big.bin", newPattern(bigSize), bigSize)
	if err != nil || up.Upload.State != "verified" {
		t.Fatalf("%v %+v", err, up)
	}
	if n := len(requestsTo(srv, "PUT", "/_parts/4")); n != 3 {
		t.Fatalf("part 4 sent %d times", n)
	}
	if len(requestsTo(srv, "POST", "/sign")) != 1 || !slices.Contains(waits, 2*time.Second) {
		t.Fatalf("signs again, or Retry-After ignored: waits %v", waits)
	}
}

// Any other refusal from storage stops the upload and gives it up.
func TestUploadFileMultipartPartRefused(t *testing.T) {
	srv, c, id := multipartEnv(t)
	srv.Fail("PUT /_parts/1", clienttest.Failure{Status: 400, RawBody: "bad request"})
	_, err := c.UploadFile(context.Background(), id, "/hum/big.bin", newPattern(bigSize), bigSize)
	ce, ok := client.AsError(err)
	if !ok || ce.Status != 400 || !strings.Contains(ce.Message, "part 1") {
		t.Fatalf("got %v", err)
	}
	if ups := srv.MultipartUploads(); ups[0].VoidReason != "aborted" {
		t.Fatalf("not given up: %+v", ups)
	}
	if n := len(requestsTo(srv, "POST", "/complete")); n != 0 {
		t.Fatal("completed after a refused part")
	}
}

// A read-back that finds other content (bytes damaged on the way) starts
// the upload over once, with a key derived from the first start's.
func TestUploadFileMultipartReadBackMismatch(t *testing.T) {
	srv, c, id := multipartEnv(t)
	srv.CorruptNextReadBack()
	up, err := c.UploadFile(context.Background(), id, "/hum/big.bin", newPattern(bigSize), bigSize)
	if err != nil || up.Upload.State != "verified" {
		t.Fatalf("%v %+v", err, up)
	}
	starts := requestsTo(srv, "POST", "/uploads:start")
	if len(starts) != 2 || starts[1].IdempotencyKey != client.RetryKey(starts[0].IdempotencyKey) {
		t.Fatalf("starts: %+v", starts)
	}
	if ups := srv.MultipartUploads(); len(ups) != 2 || ups[0].VoidReason != "hash_mismatch" || ups[1].State != "verified" {
		t.Fatalf("uploads: %+v", ups)
	}

	// Twice in a row: the server's HASH_MISMATCH is the answer.
	srv2, c2, id2 := multipartEnv(t)
	srv2.CorruptNextReadBack()
	srv2.CorruptNextReadBack()
	_, err = c2.UploadFile(context.Background(), id2, "/hum/big.bin", newPattern(bigSize), bigSize)
	if ce, ok := client.AsError(err); !ok || ce.Code != apierr.HashMismatch || len(requestsTo(srv2, "POST", "/uploads:start")) != 2 {
		t.Fatalf("got %v", err)
	}
}

// Content that changed while its parts went up fails the read-back; that
// is not retried.
func TestUploadFileMultipartContentChanged(t *testing.T) {
	srv, c, id := multipartEnv(t)
	p := newPattern(bigSize)
	c.Progress = func(pr client.UploadProgress) {
		if pr.Phase == "sending" && pr.Parts == 0 {
			p.seed.Store(1) // after hashing, before the first part
		}
	}
	_, err := c.UploadFile(context.Background(), id, "/hum/big.bin", p, bigSize)
	ce, ok := client.AsError(err)
	if !ok || ce.Code != apierr.InvalidArgument || !strings.Contains(ce.Message, "changed") {
		t.Fatalf("got %v", err)
	}
	if n := len(requestsTo(srv, "POST", "/uploads:start")); n != 1 {
		t.Fatalf("started %d times", n)
	}
}

// The client polls with backoff until the read-back is done.
func TestUploadFileMultipartPolls(t *testing.T) {
	srv, c, id := multipartEnv(t)
	srv.SetMultipart(clienttest.MultipartOptions{PartSize: 8 << 20, VerifyAfterGets: 3})
	var waits []time.Duration
	c.Sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	up, err := c.UploadFile(context.Background(), id, "/hum/big.bin", newPattern(bigSize), bigSize)
	if err != nil || up.Upload.State != "verified" || up.Upload.VerifiedAt == "" {
		t.Fatalf("%v %+v", err, up)
	}
	if n := len(requestsTo(srv, "GET", "")); n != 4 {
		t.Fatalf("%d GETs", n)
	}
	if want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}; !slices.Equal(waits, want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
}

// Cancelling (Ctrl-C) stops sending and gives the upload up anyway.
func TestUploadFileMultipartCancelled(t *testing.T) {
	srv, c, id := multipartEnv(t)
	c.UploadConcurrency = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Progress = func(pr client.UploadProgress) {
		if pr.Parts == 2 {
			cancel()
		}
	}
	_, err := c.UploadFile(ctx, id, "/hum/big.bin", newPattern(bigSize), bigSize)
	if err == nil {
		t.Fatal("no error after cancel")
	}
	if ups := srv.MultipartUploads(); ups[0].VoidReason != "aborted" {
		t.Fatalf("not given up: %+v", ups)
	}
	if n := len(requestsTo(srv, "PUT", "")); n > 3 {
		t.Fatalf("%d parts sent after cancel", n)
	}
}

// A deployment without multipart answers 503 to start: retried, then
// returned.
func TestUploadFileMultipartDisabled(t *testing.T) {
	srv, c, id := multipartEnv(t)
	srv.SetMultipart(clienttest.MultipartOptions{Disabled: true})
	_, err := c.UploadFile(context.Background(), id, "/hum/big.bin", newPattern(bigSize), bigSize)
	if ce, ok := client.AsError(err); !ok || ce.Code != apierr.Unavailable || ce.Attempts != client.DefaultMaxRetries+1 {
		t.Fatalf("got %v", err)
	}
}

// The five calls as they are.
func TestMultipartCalls(t *testing.T) {
	srv, c, id := multipartEnv(t)
	ctx := context.Background()
	p := newPattern(bigSize)
	blob := p.blob(t)
	st, err := c.StartUpload(ctx, id, "/hum/x.bin", blob, bigSize, "k1")
	if err != nil || st.State != "receiving" || st.PartCount != 13 || st.PartSize != 8<<20 || st.ExpiresAt == "" {
		t.Fatalf("start: %v %+v", err, st)
	}
	parts, err := c.SignUploadParts(ctx, id, st.UploadID, []int{13, 1})
	if err != nil || len(parts) != 2 || parts[0].Part != 13 || parts[0].Method != "PUT" ||
		parts[0].Headers["Content-Length"] != jsonInt(bigSize-12*(8<<20)) || parts[0].ExpiresAt.IsZero() {
		t.Fatalf("sign: %v %+v", err, parts)
	}
	_, err = c.CompleteUpload(ctx, id, st.UploadID, "k2")
	ce, ok := client.AsError(err)
	if !ok || ce.Code != apierr.BlobMissing || !strings.Contains(string(ce.Details), `"missing_parts":[1,2,3`) {
		t.Fatalf("complete: %v", err)
	}
	got, err := c.GetUpload(ctx, id, st.UploadID)
	if err != nil || got.State != "receiving" {
		t.Fatalf("get: %v %+v", err, got)
	}
	if err := c.AbortUpload(ctx, id, st.UploadID, "k3"); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.GetUpload(ctx, id, st.UploadID); got.State != "void" || got.VoidReason != "aborted" {
		t.Fatalf("after abort: %+v", got)
	}
	if _, err := c.SignUploadParts(ctx, id, st.UploadID, []int{1}); err == nil {
		t.Fatal("signed a void upload")
	}
	if _, err := c.StartUpload(ctx, id, "/hum/x.bin", blob, client.MaxUploadSize, "k4"); err == nil {
		t.Fatal("start under 100 MB accepted")
	}
	_ = srv
}

// uploads:check said the draft had the content, but the changes say it is
// still in a multipart upload being read back: the client waits for that
// upload and posts again, rather than sending 2 GiB once more.
func TestWriteChangesAfterUploadWaitsForReadBack(t *testing.T) {
	blob := "sha256:" + strings.Repeat("ab", 32)
	var calls []string
	var mu sync.Mutex
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path+" "+r.Header.Get("Idempotency-Key"))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/changes") && r.Header.Get("Idempotency-Key") == "k":
			w.WriteHeader(422)
			fmt.Fprintf(w, `{"error":{"code":"BLOB_MISSING","message":"m","next":[],"details":{"missing":[{"path":"/hum/a","sha256":%q,"size":5,"upload_id":"u_01JFR50000000000000000009001","state":"received"}]},"retryable":false}}`, blob)
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/changes"):
			fmt.Fprint(w, `{"draft_id":"d_1","rev":1}`)
		case r.Method == "GET":
			gets++
			state := "received"
			if gets > 1 {
				state = "verified"
			}
			fmt.Fprintf(w, `{"upload_id":"u_01JFR50000000000000000009001","sha256":%q,"size":5,"state":%q}`, blob, state)
		default:
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	c := client.New(srv.URL, clienttest.Key)
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	up := &client.FileUpload{SHA256: blob, Size: 5, Skipped: true}
	res, err := c.WriteChangesAfterUpload(context.Background(), "d_1", client.ChangesRequest{
		Changes: []client.Change{{Path: "/hum/a", Op: "add", NewBlob: blob}}}, "k", up, noRead{})
	if err != nil || res.Rev != 1 || up.Upload == nil || up.Upload.State != "verified" || up.Reuploaded {
		t.Fatalf("%v %+v %+v", err, res, up)
	}
	want := []string{"POST /api/v1/drafts/d_1/changes k", "GET /api/v1/drafts/d_1/uploads/u_01JFR50000000000000000009001 ",
		"GET /api/v1/drafts/d_1/uploads/u_01JFR50000000000000000009001 ", "POST /api/v1/drafts/d_1/changes " + client.RetryKey("k")}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls %v", calls)
	}
}
