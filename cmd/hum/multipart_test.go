package main

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// hum write over 100 MB goes up as a multipart upload (D46), from a file
// or from stdin spooled to a temporary file, with progress on stderr.

// bigContent is a little over the PUT limit: 13 parts of 8 MiB.
func bigContent() string {
	block := make([]byte, 65521)
	rng := rand.New(rand.NewPCG(3, 4))
	for i := range block {
		block[i] = byte(rng.Uint32())
	}
	size := client.MaxUploadSize + 3<<20 + 7
	return strings.Repeat(string(block), size/len(block)+1)[:size]
}

func TestWriteMultipart(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	srv.SetMultipart(clienttest.MultipartOptions{PartSize: 8 << 20})
	r := run(t, srv, nil, "", "draft", "new", "huge", "--paths", "/hum/")
	id := r.out(t)["draft_id"].(string)
	data := bigContent()
	blob := clienttest.Blob(data)
	file := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}

	r = run(t, srv, env{"HUM_DRAFT": id}, "", "write", "/hum/big.bin", "--from", file, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "uploaded "+itoa(len(data))+" bytes as "+blob+" in 13 parts\n") ||
		!strings.Contains(r.stdout, "wrote /hum/big.bin to "+id+" (add), now rev 1") {
		t.Fatalf("write: exit %d: %s\n%s", r.code, r.stdout, r.stderr)
	}
	for _, line := range []string{
		"hum: uploading /hum/big.bin: 0% (0 of 103 MiB, 0 of 13 parts)\n",
		"hum: uploading /hum/big.bin: 100% (103 of 103 MiB, 13 of 13 parts)\n",
		"hum: /hum/big.bin sent; waiting for the server to verify it\n",
	} {
		if !strings.Contains(r.stderr, line) {
			t.Fatalf("stderr lacks %q:\n%s", line, r.stderr)
		}
	}
	if n := strings.Count(r.stderr, "hum: uploading "); n < 3 || n > 11 {
		t.Fatalf("%d progress lines:\n%s", n, r.stderr)
	}
	if ups := srv.MultipartUploads(); len(ups) != 1 || ups[0].State != "verified" || ups[0].Path != "/hum/big.bin" {
		t.Fatalf("uploads: %+v", ups)
	}

	// Piped on stdin: spooled to a temporary file, then the same upload.
	// The draft already has the content, so nothing is sent again.
	r = run(t, srv, env{"HUM_DRAFT": id}, data, "write", "/hum/copy.bin", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, blob+" ("+itoa(len(data))+" bytes) is already in "+id) {
		t.Fatalf("stdin: exit %d: %s\n%s", r.code, r.stdout, r.stderr)
	}
	// Other content on stdin goes up in parts.
	other := "x" + data[1:]
	r = run(t, srv, env{"HUM_DRAFT": id}, other, "write", "/hum/other.bin")
	if r.code != 0 || r.out(t)["rev"] != float64(3) {
		t.Fatalf("stdin upload: exit %d: %s\n%s", r.code, r.stdout, r.stderr)
	}
	if ups := srv.MultipartUploads(); len(ups) != 2 || ups[1].SHA256 != clienttest.Blob(other) || ups[1].State != "verified" {
		t.Fatalf("uploads: %+v", ups)
	}
	if staged := srv.Staged(id)[clienttest.Blob(other)]; staged != other {
		t.Fatal("stdin content not staged as piped")
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
