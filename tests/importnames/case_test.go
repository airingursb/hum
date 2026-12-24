package importnames

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/gitbridge"
)

// Case collisions (#124, 12.2): two live names of one directory that fold
// alike (pgcore nameFold, 6.2) make AppendImported fail with CASE_COLLISION
// halfway through a history. gitbridge refuses such a source before it
// writes anything. For every case below the same source is first appended
// commit by commit straight into pgcore (pgImport, no gitbridge check in
// between) to learn what core says, then imported through gitbridge into
// another repo: both must agree on accept or refuse, on the code and on the
// path core names, and a refused import must leave nothing behind.

var (
	jCaron1 = string(rune(0x01f0))              // precomposed j with caron, NFC
	jCaron2 = "J" + string(rune(0x030c))        // J + combining caron, NFC too (no precomposed form)
	sharpS  = "Stra" + string(rune(0xdf)) + "e" // folds to strasse
	fullA   = string(rune(0xff41))              // fullwidth a: no case fold to a
	longS   = string(rune(0x017f))              // long s: folds to s, NFC as it is
)

// step is one commit of a source repo: files to write, symlinks and
// gitlinks to add, and files to delete.
type step struct {
	write   []string
	del     []string
	link    []string
	gitlink []string
}

var collisionCases = []struct {
	name  string
	steps []step
	// bad is the index of the commit core refuses (-1: core accepts);
	// path is the source path core names, with "/" for a directory.
	bad  int
	path string
}{
	{"README and readme in one commit", []step{{write: []string{"a.md"}}, {write: []string{"b.md"}}, {write: []string{"README", "readme"}}}, 2, "readme"},
	{"readme added next to README", []step{{write: []string{"README"}}, {write: []string{"b.md"}}, {write: []string{"readme"}}}, 2, "readme"},
	{"README added next to readme", []step{{write: []string{"readme"}}, {write: []string{"b.md"}}, {write: []string{"README"}}}, 2, "README"},
	{"Docs/a.md and docs/b.md", []step{{write: []string{"a.md"}}, {write: []string{"Docs/a.md", "docs/b.md"}}}, 1, "docs/"},
	{"docs/b.md added next to Docs", []step{{write: []string{"Docs/a.md"}}, {write: []string{"docs/b.md"}}}, 1, "docs/"},
	{"Docs/a.md added next to docs", []step{{write: []string{"docs/b.md"}}, {write: []string{"Docs/a.md"}}}, 1, "Docs/"},
	// Core re-inserts a changed file, so README is not "already there".
	{"readme changed, README added", []step{{write: []string{"readme"}}, {write: []string{"readme", "README"}}}, 1, "readme"},
	// docs gains a file (its live count changes): both directories are
	// re-inserted, one at a time in path order. Docs goes first and meets
	// the old docs row, still live.
	{"Docs added, docs grows", []step{{write: []string{"docs/b.md"}}, {write: []string{"Docs/a.md", "docs/c.md"}}}, 1, "Docs/"},
	// Docs grows first (docs is not live yet), then docs meets it.
	{"Docs grows, docs added", []step{{write: []string{"Docs/a.md"}}, {write: []string{"Docs/c.md", "docs/b.md"}}}, 1, "docs/"},
	// docs changes but keeps its count: it stays, Docs is named.
	{"Docs added, docs changes", []step{{write: []string{"docs/b.md"}}, {write: []string{"Docs/a.md", "docs/b.md"}}}, 1, "Docs/"},
	{"nested x/Docs and x/docs", []step{{write: []string{"x/Docs/a.md"}}, {write: []string{"x/docs/b.md"}}}, 1, "x/docs/"},
	{"README then readme, not at once", []step{{write: []string{"README"}}, {write: []string{"b.md"}}, {del: []string{"README"}, write: []string{"readme"}}}, -1, ""},
	{"j caron, two NFC spellings", []step{{write: []string{"a.md"}}, {write: []string{jCaron1 + ".md", jCaron2 + ".md"}}}, 1, jCaron1 + ".md"},
	{"sharp s and SS", []step{{write: []string{"a.md"}}, {write: []string{sharpS + ".md", "STRASSE.md"}}}, 1, sharpS + ".md"},
	{"file README, directory readme", []step{{write: []string{"README"}}, {write: []string{"readme/x.md"}}}, -1, ""},
	{"same name in different directories", []step{{write: []string{"a/README", "b/readme"}}}, -1, ""},

	// Several collisions in one commit: core reports the first it meets.
	// Files go in in the order gitbridge sends them (segment by segment, in
	// name order), all before any directory.
	{"A and a at the root, z/Q and z/q", []step{{write: []string{"m.md"}}, {write: []string{"A", "a", "z/Q", "z/q"}}}, 1, "a"},
	{"send order puts x/q before x.md", []step{{write: []string{"m.md"}}, {write: []string{"X.md", "x.md", "x/Q", "x/q"}}}, 1, "x/q"},
	{"file wins over an earlier, deeper directory", []step{{write: []string{"m.md"}}, {write: []string{"a/x/Docs/1", "a/x/docs/2", "z/README", "z/readme"}}}, 1, "z/readme"},
	// Directories: deepest first, then path order.
	{"deeper directory first", []step{{write: []string{"m.md"}}, {write: []string{"Docs/1", "docs/2", "x/y/Q/1", "x/y/q/2"}}}, 1, "x/y/q/"},
	{"same depth, path order", []step{{write: []string{"m.md"}}, {write: []string{"b/Q/1", "b/q/2", "a/Z/1", "a/z/2"}}}, 1, "a/z/"},
	// Three names: whatever pgcore folds alike is one group.
	{"a, A and fullwidth a", []step{{write: []string{"m.md"}}, {write: []string{"a.md", "A.md", fullA + ".md"}}}, 1, "a.md"},
	{"fullwidth a stays, a added", []step{{write: []string{fullA + ".md"}}, {write: []string{"a.md"}}}, -1, ""},
	{"S, s and long s", []step{{write: []string{"m.md"}}, {write: []string{"s.md", "S.md", longS + ".md"}}}, 1, "s.md"},
	{"long s stays, S and s added", []step{{write: []string{longS + ".md"}}, {write: []string{"S.md", "s.md"}}}, 1, "S.md"},
	{"three directories", []step{{write: []string{"m.md"}}, {write: []string{"S/1", "s/2", longS + "/3"}}}, 1, "s/"},
	{"long s directory stays, S and s added", []step{{write: []string{longS + "/3"}}, {write: []string{"S/1", "s/2"}}}, 1, "S/"},

	// A symlink or a gitlink is a file to core: alone it keeps a directory
	// live.
	{"symlink keeps Docs live", []step{{link: []string{"Docs/link"}}, {write: []string{"docs/x.md"}}}, 1, "docs/"},
	{"gitlink keeps Docs live", []step{{gitlink: []string{"Docs/sub"}}, {write: []string{"docs/x.md"}}}, 1, "docs/"},
	{"symlink added next to docs", []step{{write: []string{"docs/x.md"}}, {link: []string{"Docs/link"}}}, 1, "Docs/"},

	// Directories that lose children go first, so one emptied by the commit
	// is gone before its other spelling comes in.
	{"docs emptied, Docs added", []step{{write: []string{"docs/x.md"}}, {del: []string{"docs/x.md"}, write: []string{"Docs/y.md"}}}, -1, ""},
	{"Docs emptied, docs added", []step{{write: []string{"Docs/x.md"}}, {del: []string{"Docs/x.md"}, write: []string{"docs/y.md"}}}, -1, ""},
	// docs loses a file but stays, so Docs still meets it.
	{"docs shrinks, Docs added", []step{{write: []string{"docs/x.md", "docs/z.md"}}, {del: []string{"docs/x.md"}, write: []string{"Docs/y.md"}}}, 1, "Docs/"},
	{"Docs shrinks, docs added", []step{{write: []string{"Docs/x.md", "Docs/z.md"}}, {del: []string{"Docs/x.md"}, write: []string{"docs/y.md"}}}, 1, "docs/"},
}

func (r *srcRepo) apply(s step, msg string) string {
	r.t.Helper()
	if len(s.del) > 0 {
		r.git(nil, append([]string{"rm", "-q", "--"}, s.del...)...)
	}
	var add []string
	for _, p := range append(append([]string{}, s.write...), s.link...) {
		full := filepath.Join(r.dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			r.t.Fatal(err)
		}
		add = append(add, p)
	}
	for _, p := range s.write {
		if err := os.WriteFile(filepath.Join(r.dir, p), []byte(p+" "+msg+"\n"), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	for _, p := range s.link {
		if err := os.Symlink("target-"+msg, filepath.Join(r.dir, p)); err != nil {
			r.t.Fatal(err)
		}
	}
	if len(add) > 0 {
		r.git(nil, append([]string{"add", "--"}, add...)...)
	}
	// A gitlink goes into the index only: nothing is checked out for it.
	for _, p := range s.gitlink {
		r.git(nil, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+","+p)
	}
	r.git(nil, "commit", "-q", "--allow-empty", "-m", msg)
	return r.git(nil, "rev-parse", "HEAD")
}

func mustSHA(t *testing.T, s string) core.SHA1 {
	t.Helper()
	id, err := gitbridge.ParseSHA(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// pgImport appends the source commits to repo's legacy line straight
// through pgcore, each commit's diff-tree as its file list in the order
// gitbridge sends it: deletes first, then the rest segment by segment in
// name order (git's own order sorts a directory as if its name ended in
// "/", so a.md would come before a/x). It returns the index of the commit
// core refused and its error, or -1, nil.
func (e *env) pgImport(t *testing.T, repo string, src *srcRepo, commits []string) (int, error) {
	t.Helper()
	return e.pgImportFrom(t, repo, src, "", commits)
}

// pgImportFrom is pgImport for commits whose first one has parent from,
// already on the line ("" for a root commit).
func (e *env) pgImportFrom(t *testing.T, repo string, src *srcRepo, from string, commits []string) (int, error) {
	t.Helper()
	if _, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, repo); err != nil {
		t.Fatal(err)
	}
	prefix := "/" + repo + "/"
	for i, c := range commits {
		out := src.git(nil, "diff-tree", "-r", "-z", "--no-renames", "--root", "--no-commit-id", c)
		fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
		var dels, rest []core.ImportedFile
		for j := 0; j+1 < len(fields); j += 2 {
			meta := strings.Fields(strings.TrimPrefix(fields[j], ":"))
			path := fields[j+1]
			if meta[4] == "D" {
				dels = append(dels, core.ImportedFile{Path: prefix + path, Op: core.OpDelete})
				continue
			}
			mode, _ := strconv.ParseUint(meta[1], 8, 32)
			cm, err := gitbridge.CoreMode(uint32(mode))
			if err != nil {
				t.Fatal(err)
			}
			body := meta[3] // a gitlink: the submodule commit, as gitbridge stores it
			if mode != 0o160000 {
				body = src.git(nil, "cat-file", "blob", meta[3]) + "\n"
			}
			info, err := e.svc.PutBlob(e.ctx, 1, int64(len(body)), strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			op := core.OpAdd
			if meta[4] == "M" {
				op = core.OpModify
			}
			h := info.SHA256
			rest = append(rest, core.ImportedFile{Path: prefix + path, Op: op, Blob: &h, Mode: cm})
		}
		sort.SliceStable(rest, func(a, b int) bool { return sendBefore(rest[a].Path, rest[b].Path) })
		req := core.ImportedChangeset{Repo: repo, GitSHA: mustSHA(t, c),
			TreeSHA:    mustSHA(t, src.git(nil, "rev-parse", c+"^{tree}")),
			AuthorName: "Ada Example", AuthorEmail: "ada@example.com",
			RawMessage: []byte("m\n"), Files: append(dels, rest...)}
		if i > 0 {
			req.Parents = []core.SHA1{mustSHA(t, commits[i-1])}
		} else if from != "" {
			req.Parents = []core.SHA1{mustSHA(t, from)}
		}
		if _, err := e.svc.AppendImported(e.ctx, e.admin, req); err != nil {
			return i, err
		}
	}
	return -1, nil
}

// sendBefore is gitbridge's send order of two file paths: segment by
// segment, in name order.
func sendBefore(a, b string) bool {
	sa, sb := strings.Split(a, "/"), strings.Split(b, "/")
	for i := 0; i < len(sa) && i < len(sb); i++ {
		if sa[i] != sb[i] {
			return sa[i] < sb[i]
		}
	}
	return len(sa) < len(sb)
}

func TestImportCaseCollisionsAgreeWithPgcore(t *testing.T) {
	e := newEnv(t)
	for i, c := range collisionCases {
		t.Run(c.name, func(t *testing.T) {
			probe, repo := "p"+strconv.Itoa(i), "c"+strconv.Itoa(i)
			for _, n := range []string{probe, repo} {
				if _, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: n}); err != nil {
					t.Fatal(err)
				}
			}
			src := newSrc(t)
			var commits []string
			for j, s := range c.steps {
				commits = append(commits, src.apply(s, "c"+strconv.Itoa(j)))
			}

			// What pgcore alone says.
			at, pgErr := e.pgImport(t, probe, src, commits)
			if at != c.bad {
				t.Fatalf("pgcore refused commit %d (%v), table says %d", at, pgErr, c.bad)
			}
			var pgPath string
			if c.bad >= 0 {
				var ce *core.Error
				if !errors.As(pgErr, &ce) || ce.Code != apierr.CaseCollision {
					t.Fatalf("pgcore: want CASE_COLLISION, got %v", pgErr)
				}
				d, _ := ce.Details.(*core.CollisionDetails)
				if d == nil || d.Path != "/"+probe+"/"+c.path {
					t.Fatalf("pgcore details %#v, table says path %+q", ce.Details, c.path)
				}
				pgPath = strings.TrimPrefix(d.Path, "/"+probe+"/")
				t.Logf("pgcore: %s", ce.Message)
			}

			// What the import says.
			before := e.tableCounts(t, repo)
			res, err := e.bridge.Import(e.ctx, e.admin, gitbridge.ImportRequest{Repo: repo, RemoteURL: src.dir})
			if c.bad < 0 {
				if err != nil {
					t.Fatalf("pgcore accepts, import refused: %v", err)
				}
				if res.CommitsImported != len(commits) || res.TreeMismatches != 0 {
					t.Fatalf("result %+v", res)
				}
				return
			}
			var ce *core.Error
			if !errors.As(err, &ce) || ce.Code != apierr.CaseCollision {
				t.Fatalf("import: want CASE_COLLISION, got %v", err)
			}
			d, _ := ce.Details.(*core.CollisionDetails)
			if d == nil || d.Path != "/"+repo+"/"+pgPath {
				t.Fatalf("import details %#v, pgcore named %+q", ce.Details, pgPath)
			}
			if d.OtherPath == "" || d.OtherPath == d.Path || !strings.HasPrefix(d.OtherPath, "/"+repo+"/") {
				t.Fatalf("import OtherPath %+q", d.OtherPath)
			}
			if !strings.Contains(ce.Message, commits[c.bad]) {
				t.Fatalf("message %q does not name commit %s", ce.Message, commits[c.bad])
			}
			t.Logf("import: %s", ce.Message)

			if after := e.tableCounts(t, repo); after != before || after[2] != 0 {
				t.Fatalf("changesets, path_versions, git_map: %v before, %v after", before, after)
			}
			if n := e.count(t, `SELECT count(*) FROM refs WHERE name = $1`, "legacy/"+repo); n != 0 {
				t.Fatalf("%d legacy line(s) for %s", n, repo)
			}
			if n := e.count(t, `SELECT count(*) FROM repos WHERE name = $1 AND legacy_ref_id IS NOT NULL`, repo); n != 0 {
				t.Fatalf("repos.legacy_ref_id set for %s", repo)
			}
		})
	}
}

// A commit with a bad name and a case collision: core normalises every path
// before it writes, so it says INVALID_PATH, and so does the import.
func TestImportBadNameWinsOverCaseCollision(t *testing.T) {
	e := newEnv(t)
	for _, n := range []string{"pboth", "both"} {
		if _, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: n}); err != nil {
			t.Fatal(err)
		}
	}
	src := newSrc(t)
	c0 := src.apply(step{write: []string{"a.md"}}, "c0")
	c1 := src.apply(step{write: []string{"README", "readme", `z\y.md`}}, "c1")

	at, err := e.pgImport(t, "pboth", src, []string{c0, c1})
	var ce *core.Error
	if at != 1 || !errors.As(err, &ce) || ce.Code != apierr.InvalidPath {
		t.Fatalf("pgcore: commit %d, %v; want INVALID_PATH at 1", at, err)
	}
	_, err = e.bridge.Import(e.ctx, e.admin, gitbridge.ImportRequest{Repo: "both", RemoteURL: src.dir})
	if !errors.As(err, &ce) || ce.Code != apierr.InvalidPath || !strings.Contains(ce.Message, c1) {
		t.Fatalf("import: want INVALID_PATH naming %s, got %v", c1, err)
	}
	if d, _ := ce.Details.(*core.InvalidPathDetails); d == nil || d.Reason != "backslash" {
		t.Fatalf("details %#v", ce.Details)
	}
}

// A collision after a resume point: the resumed run must find it against
// the resume commit's tree (which it does not append again) and stop
// before it writes anything more. pgcore gets the same commits on top of
// the same first run.
func TestImportResumeCaseCollisionAgreesWithPgcore(t *testing.T) {
	e := newEnv(t)
	variants := []struct {
		name string
		bad  step
		path string
	}{
		// docs was live before the resume point and stays: Docs is named.
		{"directory", step{write: []string{"Docs/a.md"}}, "Docs/"},
		// readme stays, README is inserted; a file wins over a directory.
		{"file", step{write: []string{"Docs/a.md", "README"}}, "README"},
	}
	for i, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			probe, repo := "rp"+strconv.Itoa(i), "rr"+strconv.Itoa(i)
			src := newSrc(t)
			src.apply(step{write: []string{"docs/b.md", "readme"}}, "c0")
			c1 := src.apply(step{write: []string{"m.md"}}, "c1")
			for _, n := range []string{probe, repo} {
				if _, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: n}); err != nil {
					t.Fatal(err)
				}
				if _, err := e.bridge.Import(e.ctx, e.admin, gitbridge.ImportRequest{Repo: n, RemoteURL: src.dir}); err != nil {
					t.Fatal(err)
				}
			}
			bad := src.apply(v.bad, "c2")
			c3 := src.apply(step{write: []string{"z.md"}}, "c3")

			at, pgErr := e.pgImportFrom(t, probe, src, c1, []string{bad, c3})
			var ce *core.Error
			if at != 0 || !errors.As(pgErr, &ce) || ce.Code != apierr.CaseCollision {
				t.Fatalf("pgcore: commit %d, %v; want CASE_COLLISION at %s", at, pgErr, bad)
			}
			if d, _ := ce.Details.(*core.CollisionDetails); d == nil || d.Path != "/"+probe+"/"+v.path {
				t.Fatalf("pgcore details %#v, table says %+q", ce.Details, v.path)
			}
			t.Logf("pgcore: %s", ce.Message)

			before := e.tableCounts(t, repo)
			id := mustSHA(t, c1)
			_, err := e.bridge.Import(e.ctx, e.admin, gitbridge.ImportRequest{Repo: repo, RemoteURL: src.dir, Resume: &id})
			if !errors.As(err, &ce) || ce.Code != apierr.CaseCollision || !strings.Contains(ce.Message, bad) {
				t.Fatalf("import: want CASE_COLLISION naming %s, got %v", bad, err)
			}
			if d, _ := ce.Details.(*core.CollisionDetails); d == nil || d.Path != "/"+repo+"/"+v.path {
				t.Fatalf("import details %#v, pgcore named %+q", ce.Details, v.path)
			}
			t.Logf("import: %s", ce.Message)
			if after := e.tableCounts(t, repo); after != before || after[2] != 2 {
				t.Fatalf("changesets, path_versions, git_map: %v before, %v after", before, after)
			}
		})
	}
}
