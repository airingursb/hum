package gitbridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/text/unicode/norm"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Import of source repos with names that are not Unicode NFC (#105, 12.2).

var (
	cafeNFD = "cafe" + string(rune(0x0301)) // e + combining acute accent
	cafeNFC = "caf" + string(rune(0x00e9))  // precomposed e-acute
)

// nfcCore stores paths NFC like pgcore does (normPath, 6.2), so a non-NFC
// name that slipped through would come back from core under another name.
type nfcCore struct{ *fakeCore }

func (c *nfcCore) AppendImported(ctx context.Context, cl core.Caller, req core.ImportedChangeset) (core.ChangesetRef, error) {
	files := make([]core.ImportedFile, len(req.Files))
	for i, f := range req.Files {
		f.Path = norm.NFC.String(f.Path)
		files[i] = f
	}
	req.Files = files
	return c.fakeCore.AppendImported(ctx, cl, req)
}

// wantNotNFC checks the error is INVALID_PATH / not_nfc naming commit and
// the source path, quoted with escapes so the combining mark shows.
func wantNotNFC(t *testing.T, err error, commit, path string) {
	t.Helper()
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.InvalidPath {
		t.Fatalf("want INVALID_PATH, got %v", err)
	}
	d, ok := ce.Details.(*core.InvalidPathDetails)
	if !ok || d.Reason != "not_nfc" || d.Path != "/hum/"+path {
		t.Fatalf("details %#v", ce.Details)
	}
	if !strings.Contains(ce.Message, commit) || !strings.Contains(ce.Message, "not_nfc") {
		t.Fatalf("message %q lacks commit %s or not_nfc", ce.Message, commit)
	}
	quoted := fmt.Sprintf("%+q", path)
	if !strings.Contains(quoted, string(rune('\\'))+"u0301") || !strings.Contains(ce.Message, quoted) {
		t.Fatalf("message %q lacks escaped path %s", ce.Message, quoted)
	}
}

// wantNothingWritten checks a failed import left no trace in core: no legacy
// line (EnsureLegacyRef never ran), no changesets, no git_map rows, no blobs.
func wantNothingWritten(t *testing.T, fc *fakeCore) {
	t.Helper()
	if l, ok := fc.lines["legacy/hum"]; ok {
		t.Fatalf("legacy line created with %d changesets", len(l.sets))
	}
	if fc.repos["hum"].LegacyRef != "" {
		t.Fatalf("repo has legacy ref %q", fc.repos["hum"].LegacyRef)
	}
	if fc.appendCalls != 0 || len(fc.gitmap) != 0 || len(fc.blobs) != 0 {
		t.Fatalf("appends %d, git_map %d, blobs %d", fc.appendCalls, len(fc.gitmap), len(fc.blobs))
	}
	if m := fc.lines["main"]; len(m.sets) != 0 {
		t.Fatalf("main has %d changesets", len(m.sets))
	}
}

// 1. An NFD file name in a middle commit stops the import, even though the
// next commit renames it to NFC: every commit's tree is checked.
func TestImportRejectsNFDFileName(t *testing.T) {
	src := newTestRepo(t)
	src.write("README.md", "hi\n")
	src.commit("init")
	src.write(cafeNFD+".md", "menu\n")
	bad := strings.TrimSpace(src.commit("add nfd name"))
	os.Remove(filepath.Join(src.dir, cafeNFD+".md"))
	src.write(cafeNFC+".md", "menu\n")
	src.commit("rename to nfc")

	fc := newFakeCore()
	fc.addRepo("hum")
	_, err := newBridge(t, &nfcCore{fc}).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	wantNotNFC(t, err, bad, cafeNFD+".md")
	wantNothingWritten(t, fc)
}

// 2. NFD only in a directory name: the file name itself is ASCII. Like core,
// the error names the file path, the one AppendImported would refuse.
func TestImportRejectsNFDDirName(t *testing.T) {
	src := newTestRepo(t)
	src.write("README.md", "hi\n")
	src.write("docs/"+cafeNFD+"/menu.md", "menu\n")
	bad := strings.TrimSpace(src.commit("init"))

	fc := newFakeCore()
	fc.addRepo("hum")
	_, err := newBridge(t, &nfcCore{fc}).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	wantNotNFC(t, err, bad, "docs/"+cafeNFD+"/menu.md")
	wantNothingWritten(t, fc)
}

// 3. An NFC non-ASCII name imports, and every commit verifies against core
// (VerifyEvery 1, core stores NFC).
func TestImportAcceptsNFCName(t *testing.T) {
	src := newTestRepo(t)
	src.write(cafeNFC+".md", "menu\n")
	src.commit("init")
	src.write("docs/"+cafeNFC+"/a.md", "a\n")
	src.write(cafeNFC+".md", "menu v2\n")
	src.commit("more")

	fc := newFakeCore()
	fc.addRepo("hum")
	b := New(&nfcCore{fc}, Config{WorkDir: t.TempDir(), VerifyEvery: 1, Committer: Identity{Name: "hum", Email: "hum@noreply.example.com"}})
	res, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	if err != nil {
		t.Fatal(err)
	}
	if res.CommitsImported != 2 || res.TreeMismatches != 0 || res.FilesVerified != 1+2 {
		t.Fatalf("result %+v", res)
	}
	head := fc.lines["legacy/hum"].versions[2]
	if _, ok := head["/hum/docs/"+cafeNFC+"/a.md"]; !ok {
		t.Fatalf("legacy head %v", head)
	}
}

// 4. A rejected import writes nothing: the check runs over the whole chain
// before EnsureLegacyRef, the first write. The NFD name here is in the last
// commit, after two good ones.
func TestImportNotNFCLeavesNothing(t *testing.T) {
	src := newTestRepo(t)
	src.write("a.md", "a\n")
	src.commit("one")
	src.write("b.md", "b\n")
	src.commit("two")
	src.write("x/"+cafeNFD+".md", "c\n")
	bad := strings.TrimSpace(src.commit("three"))

	fc := newFakeCore()
	fc.addRepo("hum")
	var progress []ImportProgress
	_, err := newBridge(t, &nfcCore{fc}).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir,
		Progress: func(p ImportProgress) { progress = append(progress, p) }})
	wantNotNFC(t, err, bad, "x/"+cafeNFD+".md")
	if len(progress) != 0 {
		t.Fatalf("progress reported %+v", progress)
	}
	wantNothingWritten(t, fc)
}
