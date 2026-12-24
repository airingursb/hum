package pgcore

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// dirFix builds repo kb:
//
//	main@1: a/x.md, a/y.md, b/z.md
//	main@2: a/x.md modified
//	main@3: b/z.md modified
//	main@4: a/sub/w.md added, a/y.md deleted
//	main@5: a/x.md chmod (exec)
func dirFix(t *testing.T) *env {
	e := newEnv(t)
	e.repo("kb")
	e.commit(e.admin, put("/kb/a/x.md", "x\n"), put("/kb/a/y.md", "y\n"), put("/kb/b/z.md", "z\n"))
	e.commit(e.admin, modify("/kb/a/x.md", h("x\n"), "x2\n"))
	e.commit(e.admin, modify("/kb/b/z.md", h("z\n"), "z2\n"))
	e.commit(e.admin, put("/kb/a/sub/w.md", "w\n"), core.Change{Path: "/kb/a/y.md", Op: core.OpDelete, BaseBlob: ptr(h("y\n"))})
	e.commit(e.admin, core.Change{Path: "/kb/a/x.md", Op: core.OpChmod, BaseBlob: ptr(h("x2\n")), Mode: core.ModeExec})
	return e
}

func seqsOf(p core.HistoryPage) []int64 {
	var out []int64
	for _, e := range p.Entries {
		out = append(out, e.Seq)
	}
	return out
}

// bothWalks runs a test once with directories counted as small (the
// changesets found from the paths, wide changesets read from the paths) and
// once as large (everything read from the changesets), so both ways give
// the same answers on the same data.
func bothWalks(t *testing.T, test func(t *testing.T)) {
	for _, small := range []int{20000, 0} {
		t.Run("small="+strconv.Itoa(small), func(t *testing.T) {
			old := smallDirPaths
			smallDirPaths = small
			defer func() { smallDirPaths = old }()
			test(t)
		})
	}
}

func TestDirHistory(t *testing.T) { bothWalks(t, testDirHistory) }

func testDirHistory(t *testing.T) {
	e := dirFix(t)
	hist := func(req core.HistoryRequest) core.HistoryPage {
		t.Helper()
		p, err := e.svc.History(e.ctx, e.admin, req)
		must(t, err)
		return p
	}
	if got := seqsOf(hist(core.HistoryRequest{Path: "/kb/a/"})); !slices.Equal(got, []int64{5, 4, 2, 1}) {
		t.Fatalf("a/ history %v", got)
	}
	if got := seqsOf(hist(core.HistoryRequest{Path: "/kb/b/"})); !slices.Equal(got, []int64{3, 1}) {
		t.Fatalf("b/ history %v", got)
	}
	if got := seqsOf(hist(core.HistoryRequest{Path: "/"})); !slices.Equal(got, []int64{5, 4, 3, 2, 1}) {
		t.Fatalf("root history %v", got)
	}
	// a file history is unchanged
	if got := seqsOf(hist(core.HistoryRequest{Path: "/kb/a/x.md"})); !slices.Equal(got, []int64{5, 2, 1}) {
		t.Fatalf("file history %v", got)
	}
	// counts and files below the prefix only, sorted by path
	p := hist(core.HistoryRequest{Path: "/kb/a/", Files: true})
	e4 := p.Entries[1]
	if e4.FileCount != 2 || len(e4.Files) != 2 || e4.Files[0].Path != "/kb/a/sub/w.md" || e4.Files[0].Op != core.OpAdd ||
		e4.Files[1].Path != "/kb/a/y.md" || e4.Files[1].Op != core.OpDelete || e4.FilesTruncated {
		t.Fatalf("entry 4 %+v", e4)
	}
	if e1 := p.Entries[3]; e1.FileCount != 2 || len(e1.Files) != 2 {
		t.Fatalf("entry 1 %+v", e1)
	}
	if e5 := p.Entries[0]; e5.Files[0].Op != core.OpChmod || e5.Files[0].NewMode != core.ModeExec || e5.By.Author != "user:root" || e5.Message == "" {
		t.Fatalf("entry 5 %+v", e5)
	}
	if p := hist(core.HistoryRequest{Path: "/kb/a/"}); p.Entries[1].Files != nil || p.Entries[1].FileCount != 2 {
		t.Fatalf("without files %+v", p.Entries[1])
	}
	// files_limit
	p = hist(core.HistoryRequest{Path: "/kb/", Files: true, FilesLimit: 1})
	if e1 := p.Entries[4]; e1.Seq != 1 || e1.FileCount != 3 || len(e1.Files) != 1 || !e1.FilesTruncated || e1.Files[0].Path != "/kb/a/x.md" {
		t.Fatalf("limited %+v", e1)
	}
	// pages
	p = hist(core.HistoryRequest{Path: "/kb/a/", Page: core.Page{Limit: 3}})
	if got := seqsOf(p); !slices.Equal(got, []int64{5, 4, 2}) || p.NextCursor != "2" {
		t.Fatalf("page 1 %v %q", got, p.NextCursor)
	}
	p = hist(core.HistoryRequest{Path: "/kb/a/", Page: core.Page{Limit: 3, Cursor: p.NextCursor}})
	if got := seqsOf(p); !slices.Equal(got, []int64{1}) || p.NextCursor != "" {
		t.Fatalf("page 2 %v %q", got, p.NextCursor)
	}
	// after and since bound the walk from below
	if got := seqsOf(hist(core.HistoryRequest{Path: "/kb/a/", After: "main@2"})); !slices.Equal(got, []int64{5, 4}) {
		t.Fatalf("after main@2 %v", got)
	}
	if got := seqsOf(hist(core.HistoryRequest{Path: "/kb/a/", After: "main@5"})); len(got) != 0 {
		t.Fatalf("after head %v", got)
	}
	var t3 time.Time
	must(t, e.pool.QueryRow(e.ctx, `SELECT created_at FROM changesets WHERE seq = 3`).Scan(&t3))
	if got := seqsOf(hist(core.HistoryRequest{Path: "/kb/a/", Since: t3})); !slices.Equal(got, []int64{5, 4}) {
		t.Fatalf("since main@3 %v", got)
	}
	if got := seqsOf(hist(core.HistoryRequest{Path: "/kb/a/", Since: time.Now().Add(time.Hour)})); len(got) != 0 {
		t.Fatalf("since future %v", got)
	}
	// at an older version
	if got := seqsOf(hist(core.HistoryRequest{Path: "/kb/a/", Version: "main@3"})); !slices.Equal(got, []int64{2, 1}) {
		t.Fatalf("at main@3 %v", got)
	}
	// a directory with no history, and one that never existed
	if got := seqsOf(hist(core.HistoryRequest{Path: "/kb/none/"})); len(got) != 0 {
		t.Fatalf("none %v", got)
	}
	_, err := e.svc.History(e.ctx, e.admin, core.HistoryRequest{Path: "/kb/a/", After: "legacy/kb@1"})
	if err == nil {
		t.Fatal("after on another line passed")
	}
	_, err = e.svc.History(e.ctx, e.admin, core.HistoryRequest{Path: "/kb//"})
	wantCode(t, err, apierr.InvalidPath)
}

func TestDirHistoryByLevel(t *testing.T) { bothWalks(t, testDirHistoryByLevel) }

func testDirHistoryByLevel(t *testing.T) {
	f := newMaskFix(t)
	hist := func(c core.Caller, path string) []int64 {
		t.Helper()
		p, err := f.svc.History(f.ctx, c, core.HistoryRequest{Path: path, Files: true})
		must(t, err)
		for _, e := range p.Entries {
			for _, x := range e.Files {
				if !f.svc.mustReadable(t, c, x.Path) {
					t.Fatalf("%s sees %s", c.KeyID, x.Path)
				}
			}
			if e.FileCount != len(e.Files) {
				t.Fatalf("count %d files %d", e.FileCount, len(e.Files))
			}
		}
		return seqsOf(p)
	}
	// main@2 only touched secret/: level 1 does not see it, nor count secret/ in main@1
	if got := hist(f.r1, "/kb/"); !slices.Equal(got, []int64{3, 1}) {
		t.Fatalf("level 1 %v", got)
	}
	if got := hist(f.r2, "/kb/"); !slices.Equal(got, []int64{3, 2, 1}) {
		t.Fatalf("level 2 %v", got)
	}
	p, err := f.svc.History(f.ctx, f.r1, core.HistoryRequest{Path: "/kb/"})
	must(t, err)
	if p.Entries[1].FileCount != 4 { // README, pub/a, int/b, agent/x
		t.Fatalf("level 1 main@1 count %d", p.Entries[1].FileCount)
	}
	// concealed directory: empty, like GET /tree
	if got := hist(f.r1, "/kb/secret/"); len(got) != 0 {
		t.Fatalf("level 1 secret/ %v", got)
	}
	// level 0 may not read int/: 403 with levels
	_, err = f.svc.History(f.ctx, f.r0, core.HistoryRequest{Path: "/kb/int/"})
	wantForbidden(t, err, "/kb/int/", lv(1))
	if got := hist(f.r0, "/kb/"); !slices.Equal(got, []int64{1}) {
		t.Fatalf("level 0 %v", got)
	}
	// session key: agent/ is denied, not counted
	p, err = f.svc.History(f.ctx, f.sess, core.HistoryRequest{Path: "/kb/", Files: true})
	must(t, err)
	if e1 := p.Entries[len(p.Entries)-1]; e1.Seq != 1 || e1.FileCount != 3 {
		t.Fatalf("session main@1 %+v", e1)
	}
	_, err = f.svc.History(f.ctx, f.other, core.HistoryRequest{Path: "/kb/"})
	wantForbidden(t, err, "/kb/", nil)
}

// mustReadable is the read decision for one path (test helper).
func (s *Service) mustReadable(t *testing.T, c core.Caller, p string) bool {
	t.Helper()
	ra, err := s.readAuth(context.Background(), c)
	must(t, err)
	return ra.file(p).OK
}

func TestTreeRecursiveLastChange(t *testing.T) {
	e := dirFix(t)
	list := func(req core.ListTreeRequest) core.TreePage {
		t.Helper()
		p, err := e.svc.ListTree(e.ctx, e.admin, req)
		must(t, err)
		return p
	}
	names := func(p core.TreePage) []string {
		var out []string
		for _, x := range p.Entries {
			out = append(out, x.Name)
		}
		return out
	}
	p := list(core.ListTreeRequest{Path: "/kb/", Recursive: true, LastChange: true})
	if got := names(p); !slices.Equal(got, []string{"a/sub/w.md", "a/x.md", "b/z.md"}) {
		t.Fatalf("recursive %v", got)
	}
	want := map[string]int64{"a/sub/w.md": 4, "a/x.md": 5, "b/z.md": 3}
	for _, x := range p.Entries {
		if x.LastChange == nil || x.LastChange.Seq != want[x.Name] || x.LastChange.CreatedAt.IsZero() {
			t.Fatalf("%s last change %+v", x.Name, x.LastChange)
		}
	}
	var got []int64
	for _, c := range p.Changes {
		got = append(got, c.Seq)
		if c.By.Author != "user:root" || c.Message == "" {
			t.Fatalf("change %+v", c)
		}
	}
	if !slices.Equal(got, []int64{5, 4, 3}) {
		t.Fatalf("changes %v", got)
	}
	// an older version, and pages
	p = list(core.ListTreeRequest{Path: "/kb/", Version: "main@3", Recursive: true, LastChange: true})
	want = map[string]int64{"a/x.md": 2, "a/y.md": 1, "b/z.md": 3}
	if got := names(p); !slices.Equal(got, []string{"a/x.md", "a/y.md", "b/z.md"}) {
		t.Fatalf("at main@3 %v", got)
	}
	for _, x := range p.Entries {
		if x.LastChange.Seq != want[x.Name] {
			t.Fatalf("at main@3 %s %d", x.Name, x.LastChange.Seq)
		}
	}
	var all []string
	cur := ""
	for i := 0; i < 5; i++ {
		p = list(core.ListTreeRequest{Path: "/kb/", Recursive: true, Page: core.Page{Limit: 2, Cursor: cur}})
		all = append(all, names(p)...)
		if p.Changes != nil || p.Entries[0].LastChange != nil {
			t.Fatal("last change without asking")
		}
		if cur = p.NextCursor; cur == "" {
			break
		}
	}
	if !slices.Equal(all, []string{"a/sub/w.md", "a/x.md", "b/z.md"}) {
		t.Fatalf("paged %v", all)
	}
	// last_change on a plain listing: files only
	p = list(core.ListTreeRequest{Path: "/kb/a/", LastChange: true})
	for _, x := range p.Entries {
		if (x.Type == core.EntryDir) != (x.LastChange == nil) {
			t.Fatalf("%s %+v", x.Name, x)
		}
	}
	p = list(core.ListTreeRequest{Path: "/kb/", Depth: 3, LastChange: true})
	if a := p.Entries[0]; a.Name != "a" || a.Children[0].Name != "sub" || a.Children[0].Children[0].LastChange.Seq != 4 {
		t.Fatalf("nested %+v", p.Entries)
	}
	// drafts are refused
	d := e.open(e.admin, "d", "/kb/")
	_, err := e.svc.ListTree(e.ctx, e.admin, core.ListTreeRequest{Path: "/kb/", Version: "draft/" + d.Draft.ID, Recursive: true})
	wantCode(t, err, apierr.InvalidArgument)
}

func TestTreeRecursiveByLevel(t *testing.T) {
	f := newMaskFix(t)
	names := func(c core.Caller) []string {
		t.Helper()
		p, err := f.svc.ListTree(f.ctx, c, core.ListTreeRequest{Path: "/kb/", Recursive: true, LastChange: true})
		must(t, err)
		var out []string
		for _, x := range p.Entries {
			out = append(out, x.Name)
		}
		for _, ch := range p.Changes {
			if ch.Seq == 2 && c.MaxLevel < 2 { // only touched secret/
				t.Fatalf("%s sees change main@2", c.KeyID)
			}
		}
		return out
	}
	if got := names(f.r1); !slices.Equal(got, []string{"README.md", "agent/x.md", "int/b.md", "pub/a.md"}) {
		t.Fatalf("level 1 %v", got)
	}
	if got := names(f.r2); len(got) != 6 {
		t.Fatalf("level 2 %v", got)
	}
	if got := names(f.sess); slices.Contains(got, "agent/x.md") {
		t.Fatalf("session %v", got)
	}
}

// A page of the root history, or of a large directory, stays bounded by the
// page even when one changeset touched every file (an import snapshot).
func TestDirHistoryLargeSnapshot(t *testing.T) { bothWalks(t, testDirHistoryLargeSnapshot) }

func testDirHistoryLargeSnapshot(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	var ch []core.Change
	for i := 0; i < 2000; i++ {
		ch = append(ch, put("/kb/d"+strconv.Itoa(i%40)+"/f"+strconv.Itoa(i)+".md", strconv.Itoa(i)+"\n"))
	}
	e.commit(e.admin, ch...)
	for i := 0; i < 30; i++ {
		e.commit(e.admin, modify("/kb/d7/f"+strconv.Itoa(7+40*i)+".md", h(strconv.Itoa(7+40*i)+"\n"), "x\n"))
	}
	p, err := e.svc.History(e.ctx, e.admin, core.HistoryRequest{Path: "/", Files: true, FilesLimit: 10})
	must(t, err)
	last := p.Entries[len(p.Entries)-1]
	if len(p.Entries) != 31 || last.Seq != 1 || last.FileCount != 2000 || len(last.Files) != 10 || !last.FilesTruncated {
		t.Fatalf("root %d entries, last %+v", len(p.Entries), last.Seq)
	}
	p, err = e.svc.History(e.ctx, e.admin, core.HistoryRequest{Path: "/kb/d7/", Page: core.Page{Limit: 5}})
	must(t, err)
	if len(p.Entries) != 5 || p.Entries[0].Seq != 31 || p.NextCursor != "27" {
		t.Fatalf("d7 %v %q", seqsOf(p), p.NextCursor)
	}
	p, err = e.svc.History(e.ctx, e.admin, core.HistoryRequest{Path: "/kb/d8/", Files: true, FilesLimit: 3})
	must(t, err)
	if !slices.Equal(seqsOf(p), []int64{1}) || p.Entries[0].FileCount != 50 || !p.Entries[0].FilesTruncated {
		t.Fatalf("d8 %v", seqsOf(p))
	}
	// First files by path bytes: f1008 < f1048 < f1088.
	var got []string
	for _, f := range p.Entries[0].Files {
		got = append(got, f.Path)
	}
	if !slices.Equal(got, []string{"/kb/d8/f1008.md", "/kb/d8/f1048.md", "/kb/d8/f1088.md"}) {
		t.Fatalf("d8 files %v", got)
	}
}

func TestTreeGitSHA1(t *testing.T) {
	e := dirFix(t)
	gitID := func(content string) string {
		sum := sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(content), content)))
		return hex.EncodeToString(sum[:])
	}
	idOf := func(x core.TreeEntry) string {
		if x.GitSHA1 == nil {
			return ""
		}
		return hex.EncodeToString(x.GitSHA1[:])
	}
	list := func(req core.ListTreeRequest) core.TreePage {
		t.Helper()
		p, err := e.svc.ListTree(e.ctx, e.admin, req)
		must(t, err)
		return p
	}
	want := map[string]string{"a/sub/w.md": gitID("w\n"), "a/x.md": gitID("x2\n"), "b/z.md": gitID("z2\n")}
	for _, x := range list(core.ListTreeRequest{Path: "/kb/", Recursive: true, GitSHA1: true}).Entries {
		if idOf(x) != want[x.Name] {
			t.Fatalf("recursive %s: %q, want %q", x.Name, idOf(x), want[x.Name])
		}
	}
	// an older version, a nested listing (directories get none) and not asked
	for _, x := range list(core.ListTreeRequest{Path: "/kb/", Version: "main@1", Recursive: true, GitSHA1: true}).Entries {
		if w := map[string]string{"a/x.md": gitID("x\n"), "a/y.md": gitID("y\n"), "b/z.md": gitID("z\n")}[x.Name]; idOf(x) != w {
			t.Fatalf("main@1 %s: %q", x.Name, idOf(x))
		}
	}
	p := list(core.ListTreeRequest{Path: "/kb/", Depth: 3, GitSHA1: true})
	if a := p.Entries[0]; a.Name != "a" || a.GitSHA1 != nil || idOf(a.Children[0].Children[0]) != gitID("w\n") {
		t.Fatalf("nested %+v", p.Entries)
	}
	for _, x := range list(core.ListTreeRequest{Path: "/kb/", Recursive: true}).Entries {
		if x.GitSHA1 != nil {
			t.Fatal("git sha1 without asking")
		}
	}
}
