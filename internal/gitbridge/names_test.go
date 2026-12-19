package gitbridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Names core refuses (pgcore normPath, 6.2) are refused before an import
// writes anything. checkName mirrors normPath; tests/importnames holds it
// against the real pgcore.

var (
	seg255 = strings.Repeat("s", 255)
	seg256 = strings.Repeat("s", 256)
	// 21 segments of 200 bytes: over 4096 in total, every segment legal.
	pathTooLong = strings.TrimSuffix(strings.Repeat(strings.Repeat("d", 199)+"/", 21), "/") + "x.md"
)

// badNames is one source path per reason, as found in a git tree.
var badNames = []struct {
	name, path, reason string
}{
	{"nfd file", cafeNFD + ".md", "not_nfc"},
	{"nfd dir", "docs/" + cafeNFD + "/menu.md", "not_nfc"},
	{".git dir", ".git/config", "reserved"},
	{".GIT dir", "a/.GIT/x", "reserved"},
	{".Git file", "a/.Git", "reserved"},
	{"backslash", `a\b.md`, "backslash"},
	{"control char", "a\x01b.md", "control_char"},
	{"del", "a\x7fb.md", "control_char"},
	{"c1 control", "a\u0085b.md", "control_char"},
	{"invalid utf-8", "a\xffb.md", "control_char"},
	{"segment 256", "d/" + seg256, "segment_too_long"},
	{"path too long", pathTooLong, "too_long"},
	{"dot", "a/./b", "dotdot"},
	{"dotdot", "a/../b", "dotdot"},
}

func TestCheckName(t *testing.T) {
	// An empty name cannot reach an import: git refuses to send a tree
	// holding one ("empty filename in tree entry"). checkName still has
	// the rule, as normPath does.
	cases := append(badNames, struct{ name, path, reason string }{"empty segment", "a//b", "empty_segment"})
	for _, c := range cases {
		if got := checkName("/hum/", c.path); got != c.reason {
			t.Errorf("%s: checkName(%+q) = %q, want %q", c.name, c.path, got, c.reason)
		}
	}
	ok := []string{"README.md", cafeNFC + ".md", "docs/" + cafeNFC + "/a.md", "d/" + seg255, ".gitignore", "a/.github/x",
		"git", "..a", "a..", "...", ".hum/merge.yaml", "日本語/ファイル.md", "name with spaces.md"}
	for _, p := range ok {
		if got := checkName("/hum/", p); got != "" {
			t.Errorf("checkName(%+q) = %q, want accepted", p, got)
		}
	}
	// The length limit counts the repo prefix: 4096 bytes in total.
	at := strings.Repeat("a/", 2000) + strings.Repeat("b", 4096-len("/hum/")-4000)
	if len("/hum/"+at) != 4096 || checkName("/hum/", at) != "" {
		t.Fatalf("4096-byte path refused (%d)", len("/hum/"+at))
	}
	if got := checkName("/hum/", at+"c"); got != "too_long" {
		t.Fatalf("4097-byte path: %q", got)
	}
	if got := checkName("/a-much-longer-repo-name/", at); got != "too_long" {
		t.Fatalf("prefix not counted: %q", got)
	}
	// Order follows normPath: total length before any segment rule.
	if got := checkName("/hum/", pathTooLong+"/.git/x"); got != "too_long" {
		t.Fatalf("too long and reserved: %q", got)
	}
	// Then segments left to right, each by the rule order of normPath.
	if got := checkName("/hum/", `a\b/.git/x`); got != "backslash" {
		t.Fatalf("backslash then reserved: %q", got)
	}
	if got := checkName("/hum/", seg256+`\`); got != "segment_too_long" {
		t.Fatalf("long segment with backslash: %q", got)
	}
	// A name core would refuse for another reason gets that reason, not
	// not_nfc.
	if got := checkName("/hum/", cafeNFD+`\x`); got != "backslash" {
		t.Fatalf("nfd and backslash: %q", got)
	}
}

// addBadCommit commits path (raw bytes, may be anything git trees can hold)
// on top of the head of src, building the trees with mktree since neither the
// file system nor git add takes every such name. Returns the new commit.
func addBadCommit(t *testing.T, src *testRepo, path, msg string) string {
	t.Helper()
	blob := gitIn(t, src.dir, []byte("bad\n"), "", "hash-object", "-w", "--stdin")
	segs := strings.Split(path, "/")
	id, mode, typ := blob, "100644", "blob"
	for i := len(segs) - 1; i >= 1; i-- {
		in := mode + " " + typ + " " + id + "\t" + segs[i] + "\x00"
		id = gitIn(t, src.dir, []byte(in), "", "mktree", "-z")
		mode, typ = "040000", "tree"
	}
	top := gitIn(t, src.dir, nil, "", "ls-tree", "-z", "HEAD")
	in := top
	if in != "" && !strings.HasSuffix(in, "\x00") {
		in += "\x00"
	}
	in += mode + " " + typ + " " + id + "\t" + segs[0] + "\x00"
	tree := gitIn(t, src.dir, []byte(in), "", "mktree", "-z")
	d := src.date()
	commit := gitIn(t, src.dir, nil, d, "commit-tree", tree, "-p", "HEAD", "-m", msg)
	src.git("update-ref", "refs/heads/main", commit)
	return commit
}

func wantInvalidPath(t *testing.T, err error, commit, path, reason string) {
	t.Helper()
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.InvalidPath {
		t.Fatalf("want INVALID_PATH, got %v", err)
	}
	d, ok := ce.Details.(*core.InvalidPathDetails)
	if !ok || d.Reason != reason || d.Path != "/hum/"+path {
		t.Fatalf("details %#v, want reason %s path %+q", ce.Details, reason, "/hum/"+path)
	}
	if !strings.Contains(ce.Message, commit) || !strings.Contains(ce.Message, "("+reason+")") {
		t.Fatalf("message %q lacks commit %s or reason", ce.Message, commit)
	}
}

// Every reason, in the last of three commits: refused before anything is
// written.
func TestImportRejectsEachReason(t *testing.T) {
	for _, c := range badNames {
		t.Run(c.name, func(t *testing.T) {
			src := newTestRepo(t)
			src.write("a.md", "a\n")
			src.commit("one")
			src.write("b.md", "b\n")
			src.commit("two")
			bad := addBadCommit(t, src, c.path, "three")

			fc := newFakeCore()
			fc.addRepo("hum")
			_, err := newBridge(t, fc).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
			wantInvalidPath(t, err, bad, c.path, c.reason)
			wantNothingWritten(t, fc)
		})
	}
}

// A bad name after the resume point stops the resumed run before it appends
// anything: the legacy line keeps what the first run wrote.
func TestImportResumeThenBadName(t *testing.T) {
	src := newTestRepo(t)
	src.write("a.md", "a\n")
	src.commit("one")
	src.write("b.md", "b\n")
	two := src.commit("two")

	fc := newFakeCore()
	fc.addRepo("hum")
	b := newBridge(t, fc)
	if _, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir}); err != nil {
		t.Fatal(err)
	}
	src.write("c.md", "c\n")
	src.commit("three")
	bad := addBadCommit(t, src, "x/.git/hooks", "four")
	src.write("d.md", "d\n")
	src.commit("five")

	appends, blobs := fc.appendCalls, len(fc.blobs)
	id := mustSHA(t, two)
	_, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir, Resume: &id})
	wantInvalidPath(t, err, bad, "x/.git/hooks", "reserved")
	if fc.appendCalls != appends || len(fc.blobs) != blobs || len(fc.lines["legacy/hum"].sets) != 2 {
		t.Fatalf("resumed run wrote: appends %d->%d, blobs %d->%d, legacy %d",
			appends, fc.appendCalls, blobs, len(fc.blobs), len(fc.lines["legacy/hum"].sets))
	}
}

// The resume commit itself is checked, from the tree loaded for the model.
func TestImportResumeCommitBadName(t *testing.T) {
	src := newTestRepo(t)
	src.write("a.md", "a\n")
	src.commit("one")
	bad := addBadCommit(t, src, `w\x.md`, "two")
	src.write("c.md", "c\n")
	src.commit("three")

	fc := newFakeCore()
	fc.addRepo("hum")
	id := mustSHA(t, bad)
	_, err := newBridge(t, fc).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir, Resume: &id})
	wantInvalidPath(t, err, bad, `w\x.md`, "backslash")
	wantNothingWritten(t, fc)
}

// One subtree at two places: the total length depends on where it is, so a
// tree accepted at a short path is checked again at a long one.
func TestImportSameTreeTwoPlaces(t *testing.T) {
	src := newTestRepo(t)
	// "a" sorts before "ddd...", so the short place is walked first.
	src.write("a/"+strings.Repeat("f", 200)+".md", "x\n")
	src.commit("one")
	sub := src.git("rev-parse", "HEAD:a")
	long := strings.TrimSuffix(strings.Repeat(strings.Repeat("d", 199)+"/", 20), "/")
	segs := strings.Split(long, "/")
	id, mode, typ := sub, "040000", "tree"
	for i := len(segs) - 1; i >= 1; i-- {
		id = gitIn(t, src.dir, []byte(mode+" "+typ+" "+id+"\t"+segs[i]+"\x00"), "", "mktree", "-z")
	}
	top := gitIn(t, src.dir, nil, "", "ls-tree", "-z", "HEAD")
	if !strings.HasSuffix(top, "\x00") {
		top += "\x00"
	}
	tree := gitIn(t, src.dir, []byte(top+"040000 tree "+id+"\t"+segs[0]+"\x00"), "", "mktree", "-z")
	bad := gitIn(t, src.dir, nil, src.date(), "commit-tree", tree, "-p", "HEAD", "-m", "two")
	src.git("update-ref", "refs/heads/main", bad)

	fc := newFakeCore()
	fc.addRepo("hum")
	_, err := newBridge(t, fc).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	wantInvalidPath(t, err, bad, long+"/"+strings.Repeat("f", 200)+".md", "too_long")
	wantNothingWritten(t, fc)
}

// One new subtree SHA added first at a short place (fine), then inside a
// directory that already exists at a deep place, where its file goes over
// 4096 bytes. The second time addedAt gets it straight from the added cache
// (no addedTree walk above it), so this holds that a cache hit still has
// its length checked against where it is.
func TestImportAddedCacheHitRechecksLength(t *testing.T) {
	file := strings.Repeat("f", 200) + ".md"
	long := strings.TrimSuffix(strings.Repeat(strings.Repeat("d", 199)+"/", 20), "/")
	for _, sameCommit := range []bool{false, true} {
		name := "later commit"
		if sameCommit {
			name = "same commit"
		}
		t.Run(name, func(t *testing.T) {
			src := newTestRepo(t)
			mktree := func(entries ...string) string {
				return gitIn(t, src.dir, []byte(strings.Join(entries, "")), "", "mktree", "-z")
			}
			blob := gitIn(t, src.dir, []byte("x\n"), "", "hash-object", "-w", "--stdin")
			sub := mktree("100644 blob " + blob + "\t" + file + "\x00")
			keep := "100644 blob " + blob + "\tk.md\x00"
			// chain puts leaf at long/, returning the root entry for it
			chain := func(leaf string) string {
				segs := strings.Split(long, "/")
				id := leaf
				for i := len(segs) - 1; i >= 1; i-- {
					id = mktree("040000 tree " + id + "\t" + segs[i] + "\x00")
				}
				return "040000 tree " + id + "\t" + segs[0] + "\x00"
			}
			atA := "040000 tree " + sub + "\ta\x00"
			deep1 := chain(mktree(keep))
			deep2 := chain(mktree(keep, atA))

			root1 := mktree(deep1)
			if !sameCommit {
				root1 = mktree(atA, deep1)
			}
			one := gitIn(t, src.dir, nil, src.date(), "commit-tree", root1, "-m", "one")
			bad := gitIn(t, src.dir, nil, src.date(), "commit-tree", mktree(atA, deep2), "-p", one, "-m", "two")
			src.git("update-ref", "refs/heads/main", bad)

			fc := newFakeCore()
			fc.addRepo("hum")
			_, err := newBridge(t, fc).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
			wantInvalidPath(t, err, bad, long+"/a/"+file, "too_long")
			wantNothingWritten(t, fc)
		})
	}
}
