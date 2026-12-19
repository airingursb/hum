package store

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newSignedFS(t *testing.T, now func() time.Time) (*FSStore, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s, err := NewFSStore(t.TempDir(),
		WithSigning(SignConfig{BaseURL: srv.URL + "/_objects/", Secret: []byte("0123456789abcdef0123456789abcdef")}),
		WithFSClock(now))
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle("/_objects/", http.StripPrefix("/_objects", s.Handler()))
	return s, srv
}

func TestFSStoreContract(t *testing.T) {
	s, _ := newSignedFS(t, time.Now)
	objectStoreContract(t, s, httpFetch(t))

	// Failed puts leave no temporary files behind.
	var leftovers []string
	_ = filepath.Walk(s.root, func(p string, info os.FileInfo, err error) error {
		if err == nil && strings.HasPrefix(info.Name(), ".put-") {
			leftovers = append(leftovers, p)
		}
		return nil
	})
	if len(leftovers) > 0 {
		t.Fatalf("temporary files left: %v", leftovers)
	}
}

func TestFSStoreSignedExpiry(t *testing.T) {
	clock := &signedClock{t: time.Unix(1_800_000_000, 0)}
	s, _ := newSignedFS(t, clock.Now)
	ctx := context.Background()
	if err := s.Put(ctx, "blobs/l1/aa/bb/x", 2, strings.NewReader("hi")); err != nil {
		t.Fatal(err)
	}
	u, err := s.SignGet(ctx, "blobs/l1/aa/bb/x", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	fetch := httpFetch(t)
	if st, b := fetch(u); st != 200 || string(b) != "hi" {
		t.Fatalf("fresh = %d %q", st, b)
	}
	clock.t = clock.t.Add(6 * time.Minute)
	if st, _ := fetch(u); st != http.StatusForbidden {
		t.Fatalf("expired = %d", st)
	}

	// Range requests work on signed URLs (large-file line reads, 8.3).
	clock.t = time.Unix(1_800_000_000, 0)
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("Range", "bytes=1-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range on signed URL = %d", resp.StatusCode)
	}
}

func TestFSStoreNoSigning(t *testing.T) {
	s, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SignGet(context.Background(), "blobs/x", time.Minute); !errors.Is(err, ErrSignUnsupported) {
		t.Fatalf("SignGet without signing: %v", err)
	}
	if _, err := NewFSStore(t.TempDir(), WithSigning(SignConfig{Secret: []byte("short")})); err == nil {
		t.Fatal("short secret accepted")
	}
}
