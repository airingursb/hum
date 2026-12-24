package store

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// versionedS3 is a tiny bucket with versioning: every PUT adds a version,
// DELETE without versionId adds a delete marker, DELETE ?versionId= removes
// that version. It checks the signature header is there (sigv4 itself is
// tested against fakeS3).
type versionedS3 struct {
	mu       sync.Mutex
	versions map[string][]string // key -> version ids, oldest first ("m" prefix = delete marker)
	next     int
	pageSize int
}

func (v *versionedS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		http.Error(w, "unsigned", 403)
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/b")
	key := strings.TrimPrefix(path, "/")
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && key == "" && q.Has("versions"):
		prefix, after := q.Get("prefix"), q.Get("version-id-marker")
		var out []string
		var keys []string
		for k, ids := range v.versions {
			if !strings.HasPrefix(k, prefix) {
				continue
			}
			for _, id := range ids {
				keys = append(keys, k)
				out = append(out, id)
			}
		}
		start := 0
		for i, id := range out {
			if id == after {
				start = i + 1
			}
		}
		end := min(start+v.pageSize, len(out))
		fmt.Fprint(w, `<ListVersionsResult>`)
		for i := start; i < end; i++ {
			tag := "Version"
			if strings.HasPrefix(out[i], "m") {
				tag = "DeleteMarker"
			}
			fmt.Fprintf(w, `<%s><Key>%s</Key><VersionId>%s</VersionId></%s>`, tag, keys[i], out[i], tag)
		}
		if end < len(out) {
			fmt.Fprintf(w, `<IsTruncated>true</IsTruncated><NextKeyMarker>%s</NextKeyMarker><NextVersionIdMarker>%s</NextVersionIdMarker>`, keys[end-1], out[end-1])
		}
		fmt.Fprint(w, `</ListVersionsResult>`)
	case r.Method == http.MethodDelete && q.Has("versionId"):
		id := q.Get("versionId")
		ids := v.versions[key]
		for i, x := range ids {
			if x == id {
				v.versions[key] = append(ids[:i:i], ids[i+1:]...)
			}
		}
		w.WriteHeader(204)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), 400)
	}
}

func (v *versionedS3) add(key string, ids ...string) {
	v.versions[key] = append(v.versions[key], ids...)
}

func TestS3DeleteVersions(t *testing.T) {
	v := &versionedS3{versions: map[string][]string{}, pageSize: 2}
	srv := httptest.NewServer(v)
	defer srv.Close()
	s, err := NewS3Store(S3Config{Endpoint: srv.URL, Bucket: "b", AccessKeyID: "a", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	key := "blobs/l1/ab/cd/abcd"
	v.add(key, "v1", "v2", "m3")
	v.add(key+".zst", "z1") // another key with the same prefix: left alone
	n, err := s.DeleteVersions(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 || len(v.versions[key]) != 0 || len(v.versions[key+".zst"]) != 1 {
		t.Fatalf("deleted %d, left %v", n, v.versions)
	}
	// Nothing left: nothing to do.
	if n, err := s.DeleteVersions(context.Background(), key); err != nil || n != 0 {
		t.Fatalf("again: %d %v", n, err)
	}
}
