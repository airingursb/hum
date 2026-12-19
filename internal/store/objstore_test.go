package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// objectStoreContract is what core relies on from any core.ObjectStore.
// fetch downloads a SignGet URL as a client would.
func objectStoreContract(t *testing.T, s core.ObjectStore, fetch func(url string) (int, []byte)) {
	ctx := context.Background()
	ids := NewULIDs(nil, nil)
	var sum core.Hash
	_, _ = rand.Read(sum[:])
	blob := BlobKey(1, sum, true)
	staging := StagingKey(ids.New("d"), ids.New("u"))

	t.Run("missing", func(t *testing.T) {
		if ok, err := s.Exists(ctx, blob); ok || err != nil {
			t.Fatalf("Exists = %v, %v", ok, err)
		}
		if _, err := s.Get(ctx, blob); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get: %v", err)
		}
		if _, err := s.GetRange(ctx, blob, 0, 10); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetRange: %v", err)
		}
		if _, err := s.GetRange(ctx, blob, 0, 0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetRange length 0: %v", err)
		}
		if err := s.Copy(ctx, blob, staging); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Copy: %v", err)
		}
		if err := s.Delete(ctx, blob); err != nil {
			t.Fatalf("Delete missing: %v", err)
		}
	})

	content := []byte("line one\nline two\nline three\n")
	t.Run("put get", func(t *testing.T) {
		if err := s.Put(ctx, staging, int64(len(content)), bytes.NewReader(content)); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t)(s.Get(ctx, staging)); !bytes.Equal(got, content) {
			t.Fatalf("Get = %q", got)
		}
		if ok, err := s.Exists(ctx, staging); !ok || err != nil {
			t.Fatalf("Exists = %v, %v", ok, err)
		}
	})

	t.Run("range", func(t *testing.T) {
		n := int64(len(content))
		cases := []struct {
			off, length int64
			want        string
		}{
			{0, 4, "line"},
			{9, 8, "line two"},
			{n - 6, 100, "three\n"},
			{0, n, string(content)},
			{n, 5, ""},
			{n + 10, 5, ""},
			{3, 0, ""},
		}
		for _, c := range cases {
			got := mustRead(t)(s.GetRange(ctx, staging, c.off, c.length))
			if string(got) != c.want {
				t.Errorf("GetRange(%d, %d) = %q, want %q", c.off, c.length, got, c.want)
			}
		}
		if _, err := s.GetRange(ctx, staging, -1, 3); err == nil {
			t.Error("negative offset accepted")
		}
		if _, err := s.GetRange(ctx, staging, 0, -3); err == nil {
			t.Error("negative length accepted")
		}
	})

	t.Run("copy delete", func(t *testing.T) {
		if err := s.Copy(ctx, staging, blob); err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(ctx, staging); err != nil {
			t.Fatal(err)
		}
		if ok, _ := s.Exists(ctx, staging); ok {
			t.Fatal("source still exists after Delete")
		}
		if got := mustRead(t)(s.Get(ctx, blob)); !bytes.Equal(got, content) {
			t.Fatalf("copy = %q", got)
		}
	})

	t.Run("overwrite and empty", func(t *testing.T) {
		k := StagingKey("d_x", ids.New("u"))
		if err := s.Put(ctx, k, 3, strings.NewReader("abc")); err != nil {
			t.Fatal(err)
		}
		if err := s.Put(ctx, k, 0, strings.NewReader("")); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t)(s.Get(ctx, k)); len(got) != 0 {
			t.Fatalf("empty object = %q", got)
		}
		if ok, _ := s.Exists(ctx, k); !ok {
			t.Fatal("empty object missing")
		}
	})

	t.Run("size mismatch", func(t *testing.T) {
		for _, body := range []string{"abc", "abcdefgh"} {
			k := StagingKey("d_x", ids.New("u"))
			err := s.Put(ctx, k, 5, strings.NewReader(body))
			if !errors.Is(err, ErrSizeMismatch) {
				t.Fatalf("Put %d bytes as 5: %v", len(body), err)
			}
			if ok, _ := s.Exists(ctx, k); ok {
				t.Fatalf("object left behind after a %d-byte body", len(body))
			}
		}
	})

	t.Run("large", func(t *testing.T) {
		big := make([]byte, 3<<20+17)
		_, _ = rand.Read(big)
		k := StagingKey("d_big", ids.New("u"))
		if err := s.Put(ctx, k, int64(len(big)), bytes.NewReader(big)); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t)(s.Get(ctx, k)); !bytes.Equal(got, big) {
			t.Fatal("large object differs")
		}
		if got := mustRead(t)(s.GetRange(ctx, k, 1<<20, 1<<20)); !bytes.Equal(got, big[1<<20:2<<20]) {
			t.Fatal("large range differs")
		}
	})

	t.Run("bad keys", func(t *testing.T) {
		for _, k := range []string{"", "/blobs/x", "blobs/../x", "blobs//x", "../x", "blobs/x/", ".", "a\\b", "a\x00b"} {
			if err := s.Put(ctx, k, 1, strings.NewReader("x")); !errors.Is(err, ErrBadKey) {
				t.Errorf("Put(%q): %v", k, err)
			}
			if _, err := s.Get(ctx, k); !errors.Is(err, ErrBadKey) {
				t.Errorf("Get(%q): %v", k, err)
			}
		}
	})

	t.Run("signed get", func(t *testing.T) {
		u, err := s.SignGet(ctx, blob, core.DownloadURLLifetime)
		if err != nil {
			t.Fatal(err)
		}
		status, body := fetch(u)
		if status != http.StatusOK || !bytes.Equal(body, content) {
			t.Fatalf("GET signed = %d %q", status, body)
		}
		tampered := strings.Replace(u, blob, BlobKey(1, core.Hash{}, true), 1)
		if status, _ := fetch(tampered); status != http.StatusForbidden {
			t.Fatalf("GET tampered = %d", status)
		}
		if _, err := s.SignGet(ctx, blob, 0); err == nil {
			t.Fatal("zero ttl accepted")
		}
	})
}

func mustRead(t *testing.T) func(io.ReadCloser, error) []byte {
	return func(rc io.ReadCloser, err error) []byte {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
}

func httpFetch(t *testing.T) func(string) (int, []byte) {
	return func(u string) (int, []byte) {
		t.Helper()
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
}

func TestBlobKeyLayout(t *testing.T) {
	var h core.Hash
	for i := range h {
		h[i] = byte(i)
	}
	hex := "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	if got := BlobKey(1, h, true); got != "blobs/l1/00/01/"+hex+".zst" {
		t.Fatalf("BlobKey = %s", got)
	}
	if got := BlobKey(2, h, false); got != "blobs/l2/00/01/"+hex {
		t.Fatalf("BlobKey = %s", got)
	}
	if got := StagingKey("d_1", "u_2"); got != "staging/d_1/u_2" {
		t.Fatalf("StagingKey = %s", got)
	}
}

// signedClock is a settable clock for expiry tests.
type signedClock struct{ t time.Time }

func (c *signedClock) Now() time.Time { return c.t }
