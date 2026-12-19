package gitbridge

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

func TestHashObjectMatchesGit(t *testing.T) {
	needGit(t)
	dir := t.TempDir()
	for _, content := range []string{"", "hello\n", "no newline", strings.Repeat("x", 70000), "\x00\x01binary"} {
		got := Hex(HashObject("blob", []byte(content)))
		want := gitIn(t, dir, []byte(content), "", "hash-object", "--stdin")
		if got != want {
			t.Errorf("blob %q: got %s want %s", content[:min(len(content), 10)], got, want)
		}
	}
	if Hex(EmptyTreeSHA) != "4b825dc642cb6eb9a060e54bf8d69288fbee4904" {
		t.Errorf("empty tree id %s", Hex(EmptyTreeSHA))
	}
}

func TestEncodeTreeMatchesMktree(t *testing.T) {
	needGit(t)
	r := newTestRepo(t)
	blob := mustSHA(t, gitIn(t, r.dir, []byte("x"), "", "hash-object", "-w", "--stdin"))
	sub := mustSHA(t, gitIn(t, r.dir, []byte(fmt.Sprintf("100644 blob %s\tf\n", Hex(blob))), "", "mktree"))
	gl := mustSHA(t, strings.Repeat("ab", 20))
	// Names chosen so the "directory sorts as name/" rule matters:
	// "a" (dir) sorts after "a.b" and "a-b" but before "a0".
	entries := []TreeEntry{
		{Name: "a0", Mode: ModeFile, ID: blob},
		{Name: "a", Mode: ModeTree, ID: sub},
		{Name: "a.b", Mode: ModeExec, ID: blob},
		{Name: "a-b", Mode: ModeSymlink, ID: blob},
		{Name: "Z", Mode: ModeFile, ID: blob},
		{Name: "mod", Mode: ModeGitlink, ID: gl},
	}
	var in strings.Builder
	for _, e := range entries {
		typ := "blob"
		switch e.Mode {
		case ModeTree:
			typ = "tree"
		case ModeGitlink:
			typ = "commit"
		}
		fmt.Fprintf(&in, "%06o %s %s\t%s\n", e.Mode, typ, Hex(e.ID), e.Name)
	}
	want := gitIn(t, r.dir, []byte(in.String()), "", "mktree", "--missing")
	data := EncodeTree(entries)
	if got := Hex(HashObject("tree", data)); got != want {
		t.Fatalf("tree id %s, git mktree %s", got, want)
	}
	parsed, err := ParseTree(data)
	if err != nil || len(parsed) != len(entries) {
		t.Fatalf("ParseTree: %v %d", err, len(parsed))
	}
	if !bytes.Equal(EncodeTree(parsed), data) {
		t.Fatal("ParseTree/EncodeTree round trip differs")
	}
}

func TestCommitEncodeMatchesCommitTree(t *testing.T) {
	needGit(t)
	r := newTestRepo(t)
	tree := gitIn(t, r.dir, nil, "", "write-tree") // empty tree
	parent := gitIn(t, r.dir, nil, "1700000000 +0530", "commit-tree", tree, "-m", "root")
	msg := "subject line\n\nbody\n\nCo-authored-by: B <b@example.com>\n"
	want := gitIn(t, r.dir, []byte(msg), "1700000100 -0700", "commit-tree", tree, "-p", parent)
	c := &Commit{
		Tree:      mustSHA(t, tree),
		Parents:   []core.SHA1{mustSHA(t, parent)},
		Author:    Signature{Name: "Ada Example", Email: "ada@example.com", When: 1700000100, TZ: -420},
		Committer: Signature{Name: "Ada Example", Email: "ada@example.com", When: 1700000100, TZ: -420},
		Message:   []byte(msg),
	}
	if got := Hex(c.ID()); got != want {
		t.Fatalf("commit id %s, git commit-tree %s\n%s", got, want, c.Encode())
	}
	raw := []byte(gitIn(t, r.dir, nil, "", "cat-file", "commit", want) + "\n")
	pc, err := ParseCommit(raw)
	if err != nil {
		t.Fatal(err)
	}
	if pc.Author.TZ != -420 || pc.Parents[0] != c.Parents[0] || string(pc.Message) != msg {
		t.Fatalf("parsed %+v", pc)
	}
	if !Rebuildable(raw) {
		t.Fatal("commit not rebuildable")
	}
	// Extra headers (e.g. encoding) survive byte for byte.
	withHdr := bytes.Replace(raw, []byte("\n\nsubject"), []byte("\nencoding ISO-8859-1\n\nsubject"), 1)
	pc, err = ParseCommit(withHdr)
	if err != nil || string(pc.ExtraHeaders) != "encoding ISO-8859-1\n" || !Rebuildable(withHdr) {
		t.Fatalf("extra headers: %v %q", err, pc.ExtraHeaders)
	}
}
