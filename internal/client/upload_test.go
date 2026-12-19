package client_test

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	_, err := c.UploadFile(context.Background(), id, "/hum/huge.bin", noRead{}, client.MaxUploadSize+1)
	ce, ok := client.AsError(err)
	if !ok || ce.Code != apierr.TooLarge || !ce.Local || !strings.Contains(ce.Message, "#85") ||
		!strings.Contains(string(ce.Details), `"limit":104857600`) {
		t.Fatalf("want local TOO_LARGE naming #85, got %v (%s)", err, ce.Details)
	}
	if n := len(srv.Requests()); n != 1 {
		t.Fatalf("sent %d requests after opening the draft", n-1)
	}
}
