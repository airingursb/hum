package main

// End-to-end test of hum write over 1 MB (#85) against a whole humd in
// this process (internal/testserver). It needs PostgreSQL: set
// HUM_TEST_PG_DSN (a role that may CREATE DATABASE); without it it skips.

import (
	"bytes"
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/testserver"
)

func TestWriteUploadE2E(t *testing.T) {
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	srv, err := testserver.Start(ctx, testserver.Options{DSN: dsn})
	if err != nil {
		t.Fatalf("start server: %v", err)
	}
	defer srv.Close()
	if _, err := client.New(srv.URL, srv.AdminKey).CreateRepo(ctx, client.CreateRepoRequest{Name: "up"}, ""); err != nil {
		t.Fatalf("create repo: %v", err)
	}
	home := t.TempDir()
	hum := func(args ...string) result {
		t.Helper()
		vars := map[string]string{"HOME": home, "HUM_SERVER": srv.URL, "HUM_KEY": srv.AdminKey,
			"HUM_CONFIG": filepath.Join(home, "none.yaml")}
		var stdout, stderr bytes.Buffer
		a := &app{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr,
			getenv: func(k string) string { return vars[k] }}
		code := a.run(ctx, args)
		r := result{code, stdout.String(), stderr.String()}
		if code != 0 {
			t.Fatalf("hum %s: exit %d: %s", strings.Join(args, " "), code, r.stdout)
		}
		return r
	}
	uploads := func(draftID string) int {
		t.Helper()
		var n int
		if err := srv.Pool.QueryRow(ctx, "SELECT count(*) FROM uploads WHERE draft_id = $1", draftID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	puts := func(stderr string) int { return strings.Count(stderr, "hum: PUT ") }

	// About 3 MB of binary content.
	data := make([]byte, 3<<20+12345)
	rng := rand.New(rand.NewPCG(85, 85))
	for i := range data {
		data[i] = byte(rng.UintN(256))
	}
	file := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	blob := client.BlobOf(data)

	id := hum("draft", "new", "big file", "--paths", "/up/").out(t)["draft_id"].(string)
	r := hum("write", "/up/big.bin", "--from", file, "--draft", id, "-v")
	if puts(r.stderr) != 1 || !strings.Contains(r.stderr, "/uploads:check") || uploads(id) != 1 {
		t.Fatalf("first write: %d PUTs, %d uploads rows\n%s", puts(r.stderr), uploads(id), r.stderr)
	}
	if got := hum("cat", "/up/big.bin", "--ref", "draft/"+id, "-H").stdout; got != string(data) {
		t.Fatalf("read back from the draft: %d bytes, want %d", len(got), len(data))
	}
	if f := hum("cat", "/up/big.bin", "--ref", "draft/"+id).out(t); f["blob"] != blob {
		t.Fatalf("blob %v, want %s", f["blob"], blob)
	}

	// The same content at another path in the same draft: the draft has
	// it, so uploads:check says no and nothing is sent.
	r = hum("write", "/up/copy.bin", "--from", file, "--draft", id, "-v", "-H")
	if puts(r.stderr) != 0 || uploads(id) != 1 || !strings.Contains(r.stdout, "not uploaded again") {
		t.Fatalf("second write: %d PUTs, %d uploads rows\n%s\n%s", puts(r.stderr), uploads(id), r.stdout, r.stderr)
	}
	if out := hum("submit", id).out(t); out["merged"] != true {
		t.Fatalf("submit: %v", out)
	}
	for _, p := range []string{"/up/big.bin", "/up/copy.bin"} {
		if got := hum("cat", p, "-H").stdout; got != string(data) {
			t.Fatalf("%s on main: %d bytes, want %d", p, len(got), len(data))
		}
	}

	// A new draft, content now on main. Whether it is sent again depends
	// on what humd makes available to a new draft (#94: archived content
	// by hash, or only this draft's own uploads), so this asserts only
	// that the write works and the content reads back; hum write uploads
	// once more if the write answers BLOB_MISSING.
	id2 := hum("draft", "new", "same again", "--paths", "/up/").out(t)["draft_id"].(string)
	r = hum("write", "/up/third.bin", "--from", file, "--draft", id2, "-v")
	if puts(r.stderr) > 1 {
		t.Fatalf("write in a new draft: %d PUTs\n%s", puts(r.stderr), r.stderr)
	}
	if got := hum("cat", "/up/third.bin", "--ref", "draft/"+id2, "-H").stdout; got != string(data) {
		t.Fatalf("third read back: %d bytes, want %d", len(got), len(data))
	}
	if f := hum("cat", "/up/third.bin", "--ref", "draft/"+id2).out(t); f["blob"] != blob {
		t.Fatalf("third blob %v, want %s", f["blob"], blob)
	}
}
