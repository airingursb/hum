package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func uploadEnv(t *testing.T) (*clienttest.Server, *client.Client, string) {
	t.Helper()
	srv := clienttest.New(nil)
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, clienttest.Key)
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	d, err := c.OpenDraft(context.Background(), client.OpenDraftRequest{Title: "big", Paths: []string{"/hum/"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	return srv, c, d.DraftID
}

func TestUploadFileChecksThenPuts(t *testing.T) {
	srv, c, id := uploadEnv(t)
	ctx := context.Background()
	data := bytes.Repeat([]byte("0123456789abcdef"), (3<<20)/16+3) // a bit over 3 MB
	blob := client.BlobOf(data)

	up, err := c.UploadFile(ctx, id, "/hum/big.bin", bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if up.SHA256 != blob || up.Size != int64(len(data)) || up.Skipped || up.Upload == nil || up.Upload.State != "verified" {
		t.Fatalf("upload: %+v", up)
	}
	reqs := srv.Requests()
	if len(reqs) != 3 { // open draft, check, put
		t.Fatalf("want 3 requests, got %d", len(reqs))
	}
	check, put := reqs[1], reqs[2]
	if check.Method != "POST" || check.Path != "/drafts/"+id+"/uploads:check" || check.IdempotencyKey != "" ||
		!strings.Contains(check.Body, `"sha256":"`+blob+`"`) || !strings.Contains(check.Body, `"path":"/hum/big.bin"`) {
		t.Fatalf("check request: %+v", check)
	}
	if put.Method != "PUT" || put.Path != "/drafts/"+id+"/uploads/"+url.PathEscape(blob) || put.IdempotencyKey != "" || put.Body != string(data) {
		t.Fatalf("put request: %s %s (%d bytes)", put.Method, put.Path, len(put.Body))
	}
	if got := srv.Staged(id)[blob]; got != string(data) {
		t.Fatalf("staged %d bytes", len(got))
	}

	// The same content again: uploads:check says the draft has it.
	up, err = c.UploadFile(ctx, id, "/hum/copy.bin", bytes.NewReader(data), int64(len(data)))
	if err != nil || !up.Skipped || up.Upload != nil || up.SHA256 != blob {
		t.Fatalf("second upload: %+v %v", up, err)
	}
	if n := len(srv.Requests()); n != 4 {
		t.Fatalf("second upload sent %d requests, want only the check", n-3)
	}

	// A change names it by new_blob.
	res, err := c.WriteChanges(ctx, id, client.ChangesRequest{ExpectedRev: 0,
		Changes: []client.Change{{Path: "/hum/big.bin", Op: "add", NewBlob: blob}}}, "")
	if err != nil || res.Rev != 1 {
		t.Fatalf("write: %+v %v", res, err)
	}
	// One never uploaded is BLOB_MISSING.
	_, err = c.WriteChanges(ctx, id, client.ChangesRequest{ExpectedRev: 1,
		Changes: []client.Change{{Path: "/hum/other.bin", Op: "add", NewBlob: client.BlobOf([]byte("nope"))}}}, "")
	if ce, ok := client.AsError(err); !ok || ce.Code != apierr.BlobMissing {
		t.Fatalf("missing blob: %v", err)
	}
}

func TestUploadFileRetriesFromTheStart(t *testing.T) {
	srv, c, id := uploadEnv(t)
	data := bytes.Repeat([]byte("y"), 1<<20+100)
	blob := client.BlobOf(data)
	srv.Fail("PUT /drafts/"+id+"/uploads/"+url.PathEscape(blob), clienttest.Failure{Status: 503, Code: apierr.Unavailable})
	up, err := c.UploadFile(context.Background(), id, "/hum/y.bin", bytes.NewReader(data), int64(len(data)))
	if err != nil || up.Upload == nil {
		t.Fatalf("upload: %+v %v", up, err)
	}
	var puts int
	for _, r := range srv.Requests() {
		if r.Method == "PUT" {
			puts++
		}
	}
	if puts != 2 || srv.Staged(id)[blob] != string(data) {
		t.Fatalf("%d PUTs, staged %d bytes", puts, len(srv.Staged(id)[blob]))
	}
}

// changing gives one content for its first read through and another after.
type changing struct {
	first, later []byte
	served       atomic.Int64
}

func (c *changing) ReadAt(p []byte, off int64) (int, error) {
	src := c.first
	if c.served.Load() >= int64(len(c.first)) {
		src = c.later
	}
	if off >= int64(len(src)) {
		return 0, io.EOF
	}
	n := copy(p, src[off:])
	c.served.Add(int64(n))
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func TestUploadFileContentChangedWhileSending(t *testing.T) {
	srv, c, id := uploadEnv(t)
	r := &changing{first: bytes.Repeat([]byte("a"), 2<<20), later: bytes.Repeat([]byte("b"), 2<<20)}
	_, err := c.UploadFile(context.Background(), id, "/hum/moving.bin", r, 2<<20)
	ce, ok := client.AsError(err)
	if !ok || ce.Code != apierr.InvalidArgument || !strings.Contains(ce.Message, "changed while it was being uploaded") {
		t.Fatalf("want a local error about the change, got %v", err)
	}
	var puts int
	for _, r := range srv.Requests() {
		if r.Method == "PUT" {
			puts++
		}
	}
	if puts != 1 {
		t.Fatalf("%d PUTs; a changed file should not be sent again", puts)
	}
}

type noRead struct{}

func (noRead) ReadAt([]byte, int64) (int, error) { return 0, errors.New("must not be read") }

func TestUploadFileTooLarge(t *testing.T) {
	srv, c, id := uploadEnv(t)
	_, err := c.UploadFile(context.Background(), id, "/hum/huge.bin", noRead{}, client.MaxMultipartSize+1)
	ce, ok := client.AsError(err)
	if !ok || ce.Code != apierr.TooLarge || !ce.Local || !strings.Contains(ce.Message, "2 GiB") ||
		!strings.Contains(string(ce.Details), `"limit":2147483648`) {
		t.Fatalf("want local TOO_LARGE naming 2 GiB, got %v (%s)", err, ce.Details)
	}
	if n := len(srv.Requests()); n != 1 {
		t.Fatalf("sent %d requests after opening the draft", n-1)
	}
}

// bigOnMain is a fake with content over 1 MB already on main, under rule.
func bigOnMain(t *testing.T, rule clienttest.BlobRule) (*clienttest.Server, *client.Client, string, []byte) {
	t.Helper()
	data := bytes.Repeat([]byte("main content "), (2<<20)/13)
	srv := clienttest.New(map[string]string{"/hum/old.bin": string(data)})
	t.Cleanup(srv.Close)
	srv.SetBlobRule(rule)
	c := client.New(srv.URL, clienttest.Key)
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	d, err := c.OpenDraft(context.Background(), client.OpenDraftRequest{Title: "again", Paths: []string{"/hum/"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	return srv, c, d.DraftID, data
}

func routesOf(srv *clienttest.Server, id string) []string {
	var out []string
	for _, r := range srv.Requests() {
		out = append(out, r.Method+" "+strings.TrimPrefix(r.Path, "/drafts/"+id))
	}
	return out
}

// uploads:check said the draft has the content, the changes said
// BLOB_MISSING (#94 fixed in changes only): upload once, post once more,
// under a key derived from the first.
func TestWriteChangesAfterUploadReuploadsOnBlobMissing(t *testing.T) {
	for _, given := range []string{"", "my-key"} {
		t.Run("key="+given, func(t *testing.T) {
			srv, c, id, data := bigOnMain(t, clienttest.BlobsCheckArchived)
			ctx := context.Background()
			blob := client.BlobOf(data)
			up, err := c.UploadFile(ctx, id, "/hum/new.bin", bytes.NewReader(data), int64(len(data)))
			if err != nil || !up.Skipped {
				t.Fatalf("upload: %+v %v (want skipped on check's word)", up, err)
			}
			req := client.ChangesRequest{ExpectedRev: 0, Changes: []client.Change{{Path: "/hum/new.bin", Op: "add", NewBlob: blob}}}
			res, err := c.WriteChangesAfterUpload(ctx, id, req, given, up, bytes.NewReader(data))
			if err != nil || res.Rev != 1 {
				t.Fatalf("write: %+v %v", res, err)
			}
			if up.Skipped || !up.Reuploaded || up.Upload == nil {
				t.Fatalf("after: %+v", up)
			}
			got := strings.Join(routesOf(srv, id)[1:], ", ")
			if want := "POST /uploads:check, POST /changes, PUT /uploads/" + url.PathEscape(blob) + ", POST /changes"; got != want {
				t.Fatalf("requests:\n%s\nwant\n%s", got, want)
			}
			reqs := srv.Requests()
			first, second := reqs[2].IdempotencyKey, reqs[4].IdempotencyKey
			if first == "" || second != client.RetryKey(first) || (given != "" && first != given) {
				t.Fatalf("keys %q then %q", first, second)
			}
			if srv.Staged(id)[blob] != string(data) {
				t.Fatal("content not staged")
			}
		})
	}
}

// Under the old permissive rule nothing is sent; under the strict one
// uploads:check already asks for it. Either way one post of the changes.
func TestWriteChangesAfterUploadOtherRules(t *testing.T) {
	for _, tc := range []struct {
		name string
		rule clienttest.BlobRule
		puts int
	}{{"archived", clienttest.BlobsArchived, 0}, {"own draft", clienttest.BlobsOwnDraft, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			srv, c, id, data := bigOnMain(t, tc.rule)
			ctx := context.Background()
			blob := client.BlobOf(data)
			up, err := c.UploadFile(ctx, id, "/hum/new.bin", bytes.NewReader(data), int64(len(data)))
			if err != nil || up.Skipped != (tc.puts == 0) {
				t.Fatalf("upload: %+v %v", up, err)
			}
			req := client.ChangesRequest{Changes: []client.Change{{Path: "/hum/new.bin", Op: "add", NewBlob: blob}}}
			if _, err := c.WriteChangesAfterUpload(ctx, id, req, "", up, bytes.NewReader(data)); err != nil || up.Reuploaded {
				t.Fatalf("write: %v, %+v", err, up)
			}
			var puts, posts int
			for _, r := range routesOf(srv, id) {
				puts += strings.Count(r, "PUT ")
				posts += strings.Count(r, "POST /changes")
			}
			if puts != tc.puts || posts != 1 {
				t.Fatalf("%d PUTs, %d posts: %v", puts, posts, routesOf(srv, id))
			}
		})
	}
}

// A BLOB_MISSING that names other content is not this upload's to fix.
func TestWriteChangesAfterUploadOtherBlobMissing(t *testing.T) {
	srv, c, id, data := bigOnMain(t, clienttest.BlobsCheckArchived)
	ctx := context.Background()
	up, err := c.UploadFile(ctx, id, "/hum/new.bin", bytes.NewReader(data), int64(len(data)))
	if err != nil || !up.Skipped {
		t.Fatalf("upload: %+v %v", up, err)
	}
	other := client.BlobOf([]byte("other"))
	req := client.ChangesRequest{Changes: []client.Change{{Path: "/hum/x.bin", Op: "add", NewBlob: other}}}
	_, err = c.WriteChangesAfterUpload(ctx, id, req, "", up, bytes.NewReader(data))
	if ce, ok := client.AsError(err); !ok || ce.Code != apierr.BlobMissing || up.Reuploaded {
		t.Fatalf("want the BLOB_MISSING as is: %v %+v", err, up)
	}
	for _, r := range routesOf(srv, id) {
		if strings.HasPrefix(r, "PUT ") {
			t.Fatalf("uploaded for another blob's BLOB_MISSING: %v", routesOf(srv, id))
		}
	}
}

// A file cut short while it is sent: the transport reports a body shorter
// than its Content-Length. That is the local "content changed" error after
// one try, not UNAVAILABLE retried as if the server were unreachable.
func TestUploadFileTruncatedWhileSending(t *testing.T) {
	srv, c, id := uploadEnv(t)
	r := &changing{first: bytes.Repeat([]byte("a"), 2<<20), later: bytes.Repeat([]byte("a"), 1<<20)}
	_, err := c.UploadFile(context.Background(), id, "/hum/cut.bin", r, 2<<20)
	ce, ok := client.AsError(err)
	if !ok || ce.Code != apierr.InvalidArgument || !ce.Local || !strings.Contains(ce.Message, "changed while it was being uploaded") || ce.Attempts != 1 {
		t.Fatalf("want a local error about the change after one try, got %v (%+v)", err, ce)
	}
	if n := len(routesOf(srv, id)); n > 3 { // open, check, at most one PUT reaching it
		t.Fatalf("requests: %v", routesOf(srv, id))
	}
}

// humd answers 403 or 413 before the body is all sent: the answer is
// used, not retried as a broken connection.
func TestUploadFileRefusedMidBody(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   apierr.Code
	}{{403, apierr.PathForbidden}, {413, apierr.TooLarge}} {
		t.Run(string(tc.code), func(t *testing.T) {
			var puts atomic.Int64
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					var req struct {
						Items []client.UploadProbe `json:"items"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					it := req.Items[0]
					fmt.Fprintf(w, `{"items":[{"path":%q,"sha256":%q,"need":true}]}`, it.Path, it.SHA256)
					return
				}
				puts.Add(1)
				_, _ = io.CopyN(io.Discard, r.Body, 64<<10) // a little, then refuse
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"error":{"code":%q,"message":"no","next":[],"details":{},"request_id":"r","retryable":false}}`, tc.code)
			}))
			defer ts.Close()
			c := client.New(ts.URL, clienttest.Key)
			c.Sleep = func(context.Context, time.Duration) error { return nil }
			data := bytes.Repeat([]byte("z"), 20<<20)
			_, err := c.UploadFile(context.Background(), "d_x", "/hum/z.bin", bytes.NewReader(data), int64(len(data)))
			ce, ok := client.AsError(err)
			if !ok {
				t.Fatalf("err %v", err)
			}
			if n := puts.Load(); n > int64(client.DefaultMaxRetries)+1 {
				t.Fatalf("%d PUTs: retried without end", n)
			}
			if ce.Code != tc.code || puts.Load() != 1 {
				t.Fatalf("got %s after %d PUTs (%v), want %s after 1", ce.Code, puts.Load(), err, tc.code)
			}
		})
	}
}
