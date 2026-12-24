package client_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// TestOpenDownloadSchemes: a download_url from the server is fetched only
// over http or https; relative URLs are taken against the server.
func TestOpenDownloadSchemes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("download sent a key")
		}
		_, _ = w.Write([]byte("bytes of " + r.URL.Path))
	}))
	defer srv.Close()
	c := client.New(srv.URL, "hum_k_test")
	ctx := context.Background()

	for _, u := range []string{srv.URL + "/_objects/a", "/_objects/b"} {
		body, err := c.OpenDownload(ctx, u)
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		data, _ := io.ReadAll(body)
		body.Close()
		if !strings.HasPrefix(string(data), "bytes of /_objects/") {
			t.Errorf("%s: %q", u, data)
		}
	}

	for _, u := range []string{"file:///etc/passwd", "ftp://example.invalid/x", "gopher://example.invalid/", "data:,hello"} {
		body, err := c.OpenDownload(ctx, u)
		if err == nil {
			body.Close()
			t.Errorf("%s: accepted", u)
			continue
		}
		e, ok := client.AsError(err)
		if !ok || e.Code != apierr.InvalidArgument || !e.Local || !strings.Contains(e.Message, "http") {
			t.Errorf("%s: %v", u, err)
		}
	}
}
