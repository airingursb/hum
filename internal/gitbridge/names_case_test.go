package gitbridge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Two names of one directory that fold alike (pgcore nameFold, 6.2) are a
// CASE_COLLISION in core; an import refuses them before it writes anything
// (#124). tests/importnames holds these cases against the real pgcore.

var (
	jCaron1 = string(rune(0x01f0))              // precomposed j with caron, NFC
	jCaron2 = "J" + string(rune(0x030c))        // J + combining caron, also NFC
	sharpS  = "Stra" + string(rune(0xdf)) + "e" // folds to strasse
)

type caseStep struct{ write, del []string }

func (r *testRepo) step(s caseStep, msg string) string {
	r.t.Helper()
	for _, p := range s.del {
		if err := os.Remove(filepath.Join(r.dir, p)); err != nil {
			r.t.Fatal(err)
		}
	}
	for _, p := range s.write {
		r.write(p, p+" "+msg+"\n")
	}
	return r.commit(msg)
}

func wantCaseCollision(t *testing.T, err error, commit, path, other string) {
	t.Helper()
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.CaseCollision {
		t.Fatalf("want CASE_COLLISION, got %v", err)
	}
	d, ok := ce.Details.(*core.CollisionDetails)
	if !ok || d.Path != "/hum/"+path || d.OtherPath != "/hum/"+other {
		t.Fatalf("details %#v, want path %+q other %+q", ce.Details, "/hum/"+path, "/hum/"+other)
	}
	src, srcOther := strings.TrimSuffix(path, "/"), strings.TrimSuffix(other, "/")
	for _, want := range []string{commit, strconv.QuoteToASCII(src), strconv.QuoteToASCII(srcOther), "(case_collision)"} {
		if !strings.Contains(ce.Message, want) {
			t.Fatalf("message %q lacks %s", ce.Message, want)
		}
	}
}

func TestImportCaseCollisions(t *testing.T) {
	cases := []struct {
		name  string
		steps []caseStep
		bad   int // commit refused, -1 = accepted
		path  string
		other string
	}{
		{"same commit", []caseStep{{write: []string{"a.md"}}, {write: []string{"b.md"}}, {write: []string{"README", "readme"}}}, 2, "readme", "README"},
		{"added next to an old one", []caseStep{{write: []string{"readme"}}, {write: []string{"b.md"}}, {write: []string{"README"}}}, 2, "README", "readme"},
		{"old one changed too", []caseStep{{write: []string{"readme"}}, {write: []string{"readme", "README"}}}, 1, "readme", "README"},
		{"directories", []caseStep{{write: []string{"a.md"}}, {write: []string{"Docs/a.md", "docs/b.md"}}}, 1, "docs/", "Docs/"},
		{"directory next to an old one", []caseStep{{write: []string{"docs/b.md"}}, {write: []string{"Docs/a.md"}}}, 1, "Docs/", "docs/"},
		{"old directory grows", []caseStep{{write: []string{"docs/b.md"}}, {write: []string{"Docs/a.md", "docs/c.md"}}}, 1, "Docs/", "docs/"},
		{"new directory, old one grows", []caseStep{{write: []string{"Docs/a.md"}}, {write: []string{"Docs/c.md", "docs/b.md"}}}, 1, "docs/", "Docs/"},
		{"nested directories", []caseStep{{write: []string{"x/y/Docs/a.md"}}, {write: []string{"x/y/docs/b.md"}}}, 1, "x/y/docs/", "x/y/Docs/"},
		{"file wins over directory", []caseStep{{write: []string{"Docs/a.md", "docs/b.md", "z/README", "z/readme"}}}, 0, "z/readme", "z/README"},
		{"j caron", []caseStep{{write: []string{jCaron1 + ".md", jCaron2 + ".md"}}}, 0, jCaron1 + ".md", jCaron2 + ".md"},
		{"sharp s", []caseStep{{write: []string{sharpS + ".md", "STRASSE.md"}}}, 0, sharpS + ".md", "STRASSE.md"},
		{"one after the other", []caseStep{{write: []string{"README"}}, {write: []string{"b.md"}}, {del: []string{"README"}, write: []string{"readme"}}}, -1, "", ""},
		{"file and directory", []caseStep{{write: []string{"README"}}, {write: []string{"readme/x.md"}}}, -1, "", ""},
		{"different directories", []caseStep{{write: []string{"a/README", "b/readme"}}}, -1, "", ""},
		// several in one commit: the first core meets
		{"root files before a subdirectory's", []caseStep{{write: []string{"m.md"}}, {write: []string{"A", "a", "z/Q", "z/q"}}}, 1, "a", "A"},
		{"x/q is sent before x.md", []caseStep{{write: []string{"m.md"}}, {write: []string{"X.md", "x.md", "x/Q", "x/q"}}}, 1, "x/q", "x/Q"},
		{"deeper directory first", []caseStep{{write: []string{"m.md"}}, {write: []string{"Docs/1", "docs/2", "x/y/Q/1", "x/y/q/2"}}}, 1, "x/y/q/", "x/y/Q/"},
		{"one name left alone, two added", []caseStep{{write: []string{"s.md"}}, {write: []string{"S.md", "ſ.md"}}}, 1, "S.md", "s.md"},
		// an emptied directory keeps its live row until core reaches it
		{"docs emptied, Docs added", []caseStep{{write: []string{"docs/x.md"}}, {del: []string{"docs/x.md"}, write: []string{"Docs/y.md"}}}, 1, "Docs/", "docs/"},
		{"Docs emptied, docs added", []caseStep{{write: []string{"Docs/x.md"}}, {del: []string{"Docs/x.md"}, write: []string{"docs/y.md"}}}, -1, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := newTestRepo(t)
			var commits []string
			for i, s := range c.steps {
				commits = append(commits, src.step(s, "c"+strconv.Itoa(i)))
			}
			fc := newFakeCore()
			fc.addRepo("hum")
			res, err := newBridge(t, fc).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
			if c.bad < 0 {
				if err != nil || res.CommitsImported != len(commits) {
					t.Fatalf("import: %+v, %v", res, err)
				}
				return
			}
			wantCaseCollision(t, err, commits[c.bad], c.path, c.other)
			wantNothingWritten(t, fc)
		})
	}
}

// A directory holding only an empty tree has no live row in core, so it
// collides with nothing. (The import still stops, later, on the local tree
// check: hum keeps no empty directory, so the tree cannot hash the same.)
func TestImportEmptyTreeIsNoDirectory(t *testing.T) {
	src := newTestRepo(t)
	src.write("docs/b.md", "b\n")
	src.commit("one")
	empty := gitIn(t, src.dir, nil, "", "mktree")
	top := gitIn(t, src.dir, nil, "", "ls-tree", "-z", "HEAD")
	if !strings.HasSuffix(top, "\x00") {
		top += "\x00"
	}
	tree := gitIn(t, src.dir, []byte(top+"040000 tree "+empty+"\tDocs\x00"), "", "mktree", "-z")
	two := gitIn(t, src.dir, nil, src.date(), "commit-tree", tree, "-p", "HEAD", "-m", "two")
	src.git("update-ref", "refs/heads/main", two)

	fc := newFakeCore()
	fc.addRepo("hum")
	_, err := newBridge(t, fc).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	var ce *core.Error
	if errors.As(err, &ce) && ce.Code == apierr.CaseCollision {
		t.Fatalf("empty tree taken for a directory: %v", err)
	}
	t.Logf("import: %v", err)
}

// The resume commit's tree is checked too, from the model loaded for it.
func TestImportResumeCommitCaseCollision(t *testing.T) {
	src := newTestRepo(t)
	src.step(caseStep{write: []string{"a.md"}}, "one")
	bad := src.step(caseStep{write: []string{"Docs/a.md", "docs/b.md"}}, "two")
	src.step(caseStep{write: []string{"c.md"}}, "three")

	fc := newFakeCore()
	fc.addRepo("hum")
	id := mustSHA(t, bad)
	_, err := newBridge(t, fc).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir, Resume: &id})
	wantCaseCollision(t, err, bad, "docs/", "Docs/")
	wantNothingWritten(t, fc)
}

// A collision after the resume point stops the resumed run before it
// appends anything; the name core reports is found against the resume
// commit's tree.
func TestImportResumeThenCaseCollision(t *testing.T) {
	src := newTestRepo(t)
	src.step(caseStep{write: []string{"readme"}}, "one")
	two := src.step(caseStep{write: []string{"b.md"}}, "two")

	fc := newFakeCore()
	fc.addRepo("hum")
	b := newBridge(t, fc)
	if _, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir}); err != nil {
		t.Fatal(err)
	}
	bad := src.step(caseStep{write: []string{"README"}}, "three")
	src.step(caseStep{write: []string{"d.md"}}, "four")

	appends, blobs := fc.appendCalls, len(fc.blobs)
	id := mustSHA(t, two)
	_, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir, Resume: &id})
	wantCaseCollision(t, err, bad, "README", "readme")
	if fc.appendCalls != appends || len(fc.blobs) != blobs || len(fc.lines["legacy/hum"].sets) != 2 {
		t.Fatalf("resumed run wrote: appends %d->%d, blobs %d->%d, legacy %d",
			appends, fc.appendCalls, blobs, len(fc.blobs), len(fc.lines["legacy/hum"].sets))
	}
}

// One colliding subtree reached in many commits is read and checked once:
// the first commit holding it is the one named.
func TestImportCaseCollisionFirstCommit(t *testing.T) {
	src := newTestRepo(t)
	src.step(caseStep{write: []string{"a.md"}}, "one")
	bad := src.step(caseStep{write: []string{"x/README", "x/readme"}}, "two")
	src.step(caseStep{write: []string{"b.md"}}, "three")

	fc := newFakeCore()
	fc.addRepo("hum")
	_, err := newBridge(t, fc).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir})
	wantCaseCollision(t, err, bad, "x/readme", "x/README")
	wantNothingWritten(t, fc)
}

func TestCollisionOrder(t *testing.T) {
	files := []string{"A", "a", "a/b", "a.md", "ab/c", "z/Q", "z/q"} // in send order
	for i := range files {
		for j := range files {
			if got := fileBefore(files[i], files[j]); got != (i < j) {
				t.Errorf("fileBefore(%q, %q) = %v", files[i], files[j], got)
			}
		}
	}
	dirs := []string{"x/y/q", "a/Z", "a/z", "b/q", "Docs"} // deepest first, then path
	for i := range dirs {
		for j := range dirs {
			if got := dirBefore(dirs[i], dirs[j]); got != (i < j) {
				t.Errorf("dirBefore(%q, %q) = %v", dirs[i], dirs[j], got)
			}
		}
	}
}

// recCore records the Files of every AppendImported call.
type recCore struct {
	*fakeCore
	files [][]core.ImportedFile
}

func (c *recCore) AppendImported(ctx context.Context, cl core.Caller, req core.ImportedChangeset) (core.ChangesetRef, error) {
	c.files = append(c.files, append([]core.ImportedFile(nil), req.Files...))
	return c.fakeCore.AppendImported(ctx, cl, req)
}

// The order AppendImported gets a commit's files in is the order nameCheck
// (fileBefore) and tests/importnames (sendBefore) assume core inserts them
// in: deletes first, then added and changed files segment by segment in
// name order, so x/q before x-y and x.md, a/b/c before a.md. Neither git's
// tree order nor a plain string sort gives that; if diff's order changes,
// this fails before the collision checks silently name the wrong path.
func TestImportSendOrder(t *testing.T) {
	src := newTestRepo(t)
	src.step(caseStep{write: []string{"k.md", "k/z", "m.md", "x.md"}}, "one")
	src.step(caseStep{del: []string{"k.md", "k/z"}, write: []string{"x.md", "x0", "x/q", "x-y", "ab", "a/b/c", "a.md"}}, "two")

	rc := &recCore{fakeCore: newFakeCore()}
	rc.addRepo("hum")
	if _, err := newBridge(t, rc).Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: src.dir}); err != nil {
		t.Fatal(err)
	}
	type sent struct {
		op   core.FileOp
		path string
	}
	want := [][]sent{
		{{core.OpAdd, "k/z"}, {core.OpAdd, "k.md"}, {core.OpAdd, "m.md"}, {core.OpAdd, "x.md"}},
		{{core.OpDelete, "k/z"}, {core.OpDelete, "k.md"},
			{core.OpAdd, "a/b/c"}, {core.OpAdd, "a.md"}, {core.OpAdd, "ab"},
			{core.OpAdd, "x/q"}, {core.OpAdd, "x-y"}, {core.OpModify, "x.md"}, {core.OpAdd, "x0"}},
	}
	if len(rc.files) != len(want) {
		t.Fatalf("%d appends, want %d", len(rc.files), len(want))
	}
	for i, files := range rc.files {
		var got []sent
		for _, f := range files {
			got = append(got, sent{f.Op, strings.TrimPrefix(f.Path, "/hum/")})
		}
		if len(got) != len(want[i]) {
			t.Fatalf("commit %d: sent %v, want %v", i, got, want[i])
		}
		for j := range got {
			if got[j] != want[i][j] {
				t.Fatalf("commit %d: sent %v, want %v", i, got, want[i])
			}
		}
		// and fileBefore agrees, within the deletes and within the rest
		for j := 1; j < len(got); j++ {
			if (got[j-1].op == core.OpDelete) == (got[j].op == core.OpDelete) && !fileBefore(got[j-1].path, got[j].path) {
				t.Fatalf("commit %d: fileBefore(%q, %q) is false", i, got[j-1].path, got[j].path)
			}
		}
	}
}

func TestNameFoldIsCores(t *testing.T) {
	nc := (&importer{}).newNameCheck()
	same := [][2]string{{"README", "readme"}, {jCaron1, jCaron2}, {sharpS, "STRASSE"}, {"ﬀ", "FF"}}
	for _, p := range same {
		if nc.nameFold(p[0]) != nc.nameFold(p[1]) {
			t.Errorf("%+q and %+q fold apart", p[0], p[1])
		}
	}
	if nc.nameFold("a.md") == nc.nameFold("b.md") {
		t.Fatal("distinct names fold alike")
	}
}
