package client_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

func TestUploadContent(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 1<<20+5)
	blob := client.BlobOf(data)
	var got struct {
		method, path, ctype, auth, idem string
		length                          int64
		body                            []byte
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.ctype = r.Method, r.URL.EscapedPath(), r.Header.Get("Content-Type")
		got.auth, got.idem, got.length = r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key"), r.ContentLength
		got.body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"upload_id":"u_01JFR2K9Q8AB3CD4EF5GH6JK01","sha256":"`+blob+`","size":1048581,"is_text":true,"state":"verified"}`)
	}))
	defer srv.Close()
	c := client.New(srv.URL, "hum_k")
	up, err := c.UploadContent(context.Background(), "d_1", data)
	if err != nil {
		t.Fatal(err)
	}
	if up.SHA256 != blob || up.State != "verified" {
		t.Fatalf("upload: %+v", up)
	}
	if got.method != "PUT" || got.path != "/api/v1/drafts/d_1/uploads/"+url.PathEscape(blob) {
		t.Fatalf("request %s %s", got.method, got.path)
	}
	if got.ctype != "application/octet-stream" || got.auth != "Bearer hum_k" || got.idem != "" || got.length != int64(len(data)) || !bytes.Equal(got.body, data) {
		t.Fatalf("request headers %+v (body %d bytes)", got, len(got.body))
	}
}

func TestDownload(t *testing.T) {
	data := []byte("big content")
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.Header.Get("Authorization") != "" {
			t.Errorf("download sent the key")
		}
		if hits == 1 {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	c := client.New("http://unused.invalid", "hum_k")
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	got, err := c.Download(context.Background(), srv.URL+"/_objects/x?sig=1", client.BlobOf(data))
	if err != nil || !bytes.Equal(got, data) || hits != 2 {
		t.Fatalf("download: %v %q after %d hits", err, got, hits)
	}
	_, err = c.Download(context.Background(), srv.URL+"/x", client.BlobOf([]byte("other")))
	if ce, ok := client.AsError(err); !ok || ce.Code != apierr.Internal || !strings.Contains(ce.Message, "hashes to") {
		t.Fatalf("hash mismatch: %v", err)
	}
	// a relative link resolves against the server
	c2 := client.New(srv.URL, "hum_k")
	if got, err := c2.Download(context.Background(), "/_objects/y", ""); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("relative: %v %q", err, got)
	}
}
