package core

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// TestViewHashOf pins the view_hash encoding of 14.6 (D44 decision 4)
// against a value computed outside Go (Python hashlib over the same bytes):
// files sorted by the bytes of their paths ("/kb/z.md" before "/kb/é.md",
// whose first byte is 0xc3), each as path, 0x00, 32-byte content hash.
func TestViewHashOf(t *testing.T) {
	blob := func(b byte) Hash { var h Hash; copy(h[:], bytes.Repeat([]byte{b}, 32)); return h }
	files := []ViewFile{
		{Path: "/kb/b.md", Blob: blob(2)},
		{Path: "/kb/a.md", Blob: blob(1)},
		{Path: "/kb/é.md", Blob: blob(3)},
		{Path: "/kb/z.md", Blob: blob(4)},
	}
	got := ViewHashOf(files)
	if want := "ea25efc5d230ede4b85f7876d00a7369ffc7671e2b8804eb2948e796a02f7228"; hex.EncodeToString(got[:]) != want {
		t.Fatalf("ViewHashOf = %x, want %s", got, want)
	}
	if files[0].Path != "/kb/b.md" {
		t.Fatal("ViewHashOf reordered its input")
	}
	// Order of the input does not matter.
	rev := []ViewFile{files[3], files[2], files[1], files[0]}
	if ViewHashOf(rev) != got {
		t.Fatal("ViewHashOf depends on input order")
	}
	// The empty set hashes the empty input.
	empty := ViewHashOf(nil)
	if want := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"; hex.EncodeToString(empty[:]) != want {
		t.Fatalf("ViewHashOf(nil) = %x, want %s", empty, want)
	}
	// The 0x00 separator keeps path and hash apart: moving a byte from the
	// path into nowhere changes the result.
	if ViewHashOf([]ViewFile{{Path: "/kb/a", Blob: blob(1)}}) == ViewHashOf([]ViewFile{{Path: "/kb/a.", Blob: blob(1)}}) {
		t.Fatal("different paths hash the same")
	}
}
