package pgcore

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Masking comes before pruning (review of #161): a pruned version of a path
// the caller may not read answers what that path answers at any version,
// never 410 VERSION_PRUNED and never a Pruned marker. Otherwise the 410
// would tell a caller that a concealed path exists, and its details (range,
// rule, oldest kept version) would describe it.

const (
	pmPub    = "/kb/pub/p.json"    // level 0
	pmHid    = "/kb/pub/hid"       // a file the rule /kb/pub/hid/ puts at level 2 (concealed) inside a level-0 directory
	pmInt    = "/kb/int/p.json"    // level 1, not concealed
	pmSecret = "/kb/secret/p.json" // level 2, concealed
)

// prunedMaskFix is repo kb with the four pm* files written at s1, s2 and
// s3 under a retention rule merged at ruleSeq, each with [s1, s2) pruned,
// so every one of them is pruned at main@s1. The policy is written after
// the commits: default 0, /kb/int/ 1, /kb/pub/hid/ 2, /kb/secret/ 2.
type prunedMaskFix struct {
	*env
	ruleSeq, s1, s2, s3 int64
	r0, r1, r2          core.Caller // /kb/ read, max_level 0, 1, 2
	other               core.Caller // /ops/ read, max_level 2
	narrow              core.Caller // /kb/pub/sub/ read, max_level 2: lists /kb/pub/ but reads none of its files
}

func newPrunedMaskFix(t *testing.T) *prunedMaskFix {
	e := newEnv(t)
	e.repo("kb")
	e.repo("ops")
	f := &prunedMaskFix{env: e}
	f.ruleSeq = e.commit(e.admin, put("/kb/.hum/merge.yaml", "retention:\n  - paths: [\"**\"]\n    keep_versions: 1\n")).Seq
	paths := []string{pmPub, pmHid, pmInt, pmSecret}
	var add, second, third []core.Change
	for _, p := range paths {
		add = append(add, put(p, "1\n"))
		second = append(second, modify(p, h("1\n"), "2\n"))
		third = append(third, modify(p, h("2\n"), "3\n"))
	}
	f.s1 = e.commit(e.admin, add...).Seq
	f.s2 = e.commit(e.admin, second...).Seq
	f.s3 = e.commit(e.admin, third...).Seq
	ids, err := e.svc.pathIDsOf(e.ctx, e.pool, paths)
	must(t, err)
	for _, p := range paths {
		pruneRange(e, ids[p], f.s1, f.s2, 1, f.ruleSeq)
	}
	e.setPolicy("kb", f.s3, true, lv(0),
		core.PolicyRule{Prefix: "/kb/int/", Level: lv(1)},
		core.PolicyRule{Prefix: "/kb/pub/hid/", Level: lv(2)},
		core.PolicyRule{Prefix: "/kb/secret/", Level: lv(2)},
	)
	read := []core.Op{core.OpRead}
	f.r0 = e.leveled(0, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: read})
	f.r1 = e.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: read})
	f.r2 = e.leveled(2, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: read})
	f.other = e.leveled(2, core.IssueKeyRequest{Paths: []string{"/ops/"}, Ops: read})
	f.narrow = e.leveled(2, core.IssueKeyRequest{Paths: []string{"/kb/pub/sub/"}, Ops: read})

	// The state is really there: a key that may read all four sees each one
	// pruned at s1, so whatever hides it below is the mask.
	res, err := f.readAt(f.r2, f.at(), paths...)
	must(t, err)
	for i, r := range res.Files {
		if !r.Exists || r.Pruned == nil {
			t.Fatalf("level 2 reads %s at s1: %+v, want pruned", paths[i], r)
		}
	}
	return f
}

// at is main@s1, the version where every pm* file is pruned.
func (f *prunedMaskFix) at() string { return "main@" + strconv.FormatInt(f.s1, 10) }

func (f *prunedMaskFix) readAt(c core.Caller, version string, paths ...string) (core.ReadFilesResult, error) {
	specs := make([]core.FileReadSpec, len(paths))
	for i, p := range paths {
		specs[i] = core.FileReadSpec{Path: p}
	}
	return f.svc.ReadFiles(f.ctx, c, core.ReadFilesRequest{Version: version, Files: specs})
}

func TestPrunedMaskReadFiles(t *testing.T) {
	f := newPrunedMaskFix(t)
	at := f.at()

	// concealed: exactly like a path that does not exist, not 410
	missing, err := f.readAt(f.r1, at, "/kb/pub/none.json")
	must(t, err)
	for _, p := range []string{pmSecret, pmHid} {
		got, err := f.readAt(f.r1, at, p)
		if err != nil {
			t.Fatalf("level 1 reads concealed pruned %s: %v, want exists: false", p, err)
		}
		if got.Files[0].Exists || got.Files[0].Pruned != nil {
			t.Fatalf("level 1 reads concealed pruned %s: %+v", p, got.Files[0])
		}
		got.Files[0].Path = "/kb/pub/none.json"
		if !reflect.DeepEqual(got, missing) {
			t.Fatalf("concealed pruned %s\n got %+v\nmissing %+v", p, got, missing)
		}
	}
	// a batch marks the visible pruned files and leaves the concealed ones
	// absent, with or without line ranges
	batch, err := f.svc.ReadFiles(f.ctx, f.r1, core.ReadFilesRequest{Version: at, Files: []core.FileReadSpec{
		{Path: pmPub}, {Path: pmSecret}, {Path: pmHid}, {Path: pmInt},
		{Path: pmSecret, Lines: []core.LineRange{{From: 1, To: 1}}}, {Path: pmHid, Lines: []core.LineRange{{From: 1, To: 1}}}}})
	must(t, err)
	for i, r := range batch.Files {
		visible := i == 0 || i == 3
		if visible && (!r.Exists || r.Pruned == nil) {
			t.Fatalf("batch item %d (%s) %+v, want pruned", i, r.Path, r)
		}
		if !visible && !reflect.DeepEqual(r, core.FileResult{Path: r.Path}) {
			t.Fatalf("batch item %d (%s) %+v, want absent", i, r.Path, r)
		}
	}

	// not concealed: 403 with the levels, single or in a batch, not 410
	_, err = f.readAt(f.r0, at, pmInt)
	wantForbidden(t, err, pmInt, lv(1))
	_, err = f.readAt(f.r0, at, pmPub, pmInt)
	wantForbidden(t, err, pmInt, lv(1))
	// outside the key's paths: 403 without levels, whatever the level
	_, err = f.readAt(f.other, at, pmSecret)
	wantForbidden(t, err, pmSecret, nil)
	_, err = f.readAt(f.other, at, pmPub)
	wantForbidden(t, err, pmPub, nil)
	_, err = f.readAt(f.narrow, at, pmPub)
	wantForbidden(t, err, pmPub, nil)
	_, err = f.readAt(f.narrow, at, pmHid, pmPub)
	wantForbidden(t, err, pmHid, nil)
}

func TestPrunedMaskHistory(t *testing.T) {
	f := newPrunedMaskFix(t)
	hasPruned := func(c core.Caller, p string) bool {
		t.Helper()
		page, err := f.svc.History(f.ctx, c, core.HistoryRequest{Path: p})
		must(t, err)
		for _, x := range page.Entries {
			if x.Kind == core.HistoryPruned {
				return true
			}
		}
		return false
	}
	if !hasPruned(f.r1, pmPub) || !hasPruned(f.r2, pmSecret) || !hasPruned(f.r2, pmHid) {
		t.Fatal("history of a readable pruned path has no pruned range")
	}
	// concealed: 404 (as for any concealed path, 13.11), at the head and at
	// the pruned version, folded or expanded
	for _, p := range []string{pmSecret, pmHid} {
		for _, version := range []string{"", f.at()} {
			for _, expand := range []bool{false, true} {
				_, err := f.svc.History(f.ctx, f.r1, core.HistoryRequest{Path: p, Version: version, Expand: expand})
				wantNotFound(t, err)
			}
		}
	}
	// not concealed: 403 with the levels; outside the key's paths: 403
	_, err := f.svc.History(f.ctx, f.r0, core.HistoryRequest{Path: pmInt})
	wantForbidden(t, err, pmInt, lv(1))
	_, err = f.svc.History(f.ctx, f.r0, core.HistoryRequest{Path: pmInt, Version: f.at()})
	wantForbidden(t, err, pmInt, lv(1))
	_, err = f.svc.History(f.ctx, f.other, core.HistoryRequest{Path: pmSecret})
	wantForbidden(t, err, pmSecret, nil)
	_, err = f.svc.History(f.ctx, f.narrow, core.HistoryRequest{Path: pmPub})
	wantForbidden(t, err, pmPub, nil)
}

func TestPrunedMaskDiff(t *testing.T) {
	f := newPrunedMaskFix(t)
	before, at, head := "main@"+strconv.FormatInt(f.ruleSeq, 10), f.at(), "main@"+strconv.FormatInt(f.s3, 10)
	diff := func(c core.Caller, from, to, prefix string) (core.DiffResult, error) {
		return f.svc.Diff(f.ctx, c, core.DiffRequest{From: from, To: to, Prefix: prefix})
	}
	// entries: path, then "!" when marked pruned
	entries := func(d core.DiffResult) []string {
		var out []string
		for _, x := range d.Entries {
			s := x.Path
			if x.Pruned {
				s += "!"
			}
			out = append(out, s)
		}
		return out
	}
	all := []string{pmInt + "!", pmHid + "!", pmPub + "!", pmSecret + "!"}
	for _, c := range []struct {
		name string
		who  core.Caller
		want []string
	}{
		{"r2", f.r2, all},
		{"r1", f.r1, []string{pmInt + "!", pmPub + "!"}},
		{"r0", f.r0, []string{pmPub + "!"}},
	} {
		// absent to pruned (an add) and pruned to present (a modify)
		for _, span := range [][2]string{{before, at}, {at, head}} {
			d, err := diff(c.who, span[0], span[1], "/kb/")
			must(t, err)
			if got := entries(d); !slices.Equal(got, c.want) {
				t.Fatalf("%s %s..%s: %v, want %v", c.name, span[0], span[1], got, c.want)
			}
		}
	}
	// a key that lists /kb/pub/ but reads none of its files: no entries
	d, err := diff(f.narrow, before, at, "/kb/pub/")
	must(t, err)
	if len(d.Entries) != 0 {
		t.Fatalf("narrow key diffs /kb/pub/: %v", entries(d))
	}
	// a concealed prefix diffs like a missing one
	for _, c := range [][2]string{{"/kb/secret/", "/kb/nothere/"}, {pmSecret, "/kb/pub/none.json"}, {pmHid, "/kb/pub/none"}} {
		hidden, err := diff(f.r1, before, at, c[0])
		must(t, err)
		missing, err := diff(f.r1, before, at, c[1])
		must(t, err)
		if len(hidden.Entries) != 0 || !reflect.DeepEqual(hidden, missing) {
			t.Fatalf("%s: concealed %+v, missing %+v", c[0], hidden, missing)
		}
	}
	// a prefix the caller may not read otherwise: 403
	_, err = diff(f.r0, before, at, "/kb/int/")
	wantForbidden(t, err, "/kb/int/", lv(1))
	_, err = diff(f.r0, before, at, pmInt)
	wantForbidden(t, err, pmInt, lv(1))
	_, err = diff(f.other, before, at, "/kb/")
	wantForbidden(t, err, "/kb/", nil)
	_, err = diff(f.other, before, at, pmSecret)
	wantForbidden(t, err, pmSecret, nil)
}

func TestPrunedMaskListTree(t *testing.T) {
	f := newPrunedMaskFix(t)
	at := f.at()
	// names lists a directory, every page and every depth; "!" marks a
	// pruned entry. The repo's .hum/ (the retention rule) is left out.
	names := func(c core.Caller, version, dir string, depth, limit int) []string {
		t.Helper()
		var out []string
		cursor := ""
		for {
			p, err := f.svc.ListTree(f.ctx, c, core.ListTreeRequest{Version: version, Path: dir, Depth: depth, Page: core.Page{Limit: limit, Cursor: cursor}})
			must(t, err)
			var walk func(prefix string, es []core.TreeEntry)
			walk = func(prefix string, es []core.TreeEntry) {
				for _, e := range es {
					if e.Name == ".hum" {
						continue
					}
					s := prefix + e.Name
					if e.Pruned {
						s += "!"
					}
					out = append(out, s)
					walk(prefix+e.Name+"/", e.Children)
				}
			}
			walk("", p.Entries)
			if p.NextCursor == "" {
				return out
			}
			cursor = p.NextCursor
		}
	}
	for _, c := range []struct {
		name       string
		who        core.Caller
		version    string
		dir        string
		depth      int
		want       []string
		pagedLimit bool
	}{
		// depth 1 on a line version: the paged walk (treepage.go)
		{"r2 pub", f.r2, at, "/kb/pub/", 1, []string{"hid!", "p.json!"}, true},
		{"r1 pub", f.r1, at, "/kb/pub/", 1, []string{"p.json!"}, true},
		{"r1 kb", f.r1, at, "/kb/", 1, []string{"int", "pub"}, true},
		{"r0 kb", f.r0, at, "/kb/", 1, []string{"pub"}, true},
		{"narrow pub", f.narrow, at, "/kb/pub/", 1, nil, true},
		// depth 2: listDir
		{"r1 kb depth 2", f.r1, at, "/kb/", 2, []string{"int", "int/p.json!", "pub", "pub/p.json!"}, false},
		{"r0 kb depth 2", f.r0, at, "/kb/", 2, []string{"pub", "pub/p.json!"}, false},
		{"narrow pub depth 2", f.narrow, at, "/kb/pub/", 2, nil, false},
	} {
		limits := []int{100}
		if c.pagedLimit {
			limits = []int{1, 2, 100}
		}
		for _, limit := range limits {
			if got := names(c.who, c.version, c.dir, c.depth, limit); !slices.Equal(got, c.want) {
				t.Fatalf("%s limit %d: %v, want %v", c.name, limit, got, c.want)
			}
		}
	}
	// a draft on the pruned version lists through the overlay (listDir)
	m1 := f.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	d, err := f.svc.OpenDraft(f.ctx, m1, core.OpenDraftRequest{Title: "old", Base: at})
	must(t, err)
	f.write(m1, d.Draft.ID, 0, put("/kb/pub/c.json", "c\n"))
	if got, want := names(m1, "draft/"+d.Draft.ID, "/kb/pub/", 1, 100), []string{"c.json", "p.json!"}; !slices.Equal(got, want) {
		t.Fatalf("draft listing %v, want %v", got, want)
	}
	// a concealed directory lists like a missing one
	hidden, err := f.svc.ListTree(f.ctx, f.r1, core.ListTreeRequest{Version: at, Path: "/kb/secret/"})
	must(t, err)
	missing, err := f.svc.ListTree(f.ctx, f.r1, core.ListTreeRequest{Version: at, Path: "/kb/nothere/"})
	must(t, err)
	hidden.Path = missing.Path
	if len(hidden.Entries) != 0 || !reflect.DeepEqual(hidden, missing) {
		t.Fatalf("concealed dir %+v\nmissing dir %+v", hidden, missing)
	}
	// a directory the caller may not read otherwise: 403
	_, err = f.svc.ListTree(f.ctx, f.r0, core.ListTreeRequest{Version: at, Path: "/kb/int/"})
	wantForbidden(t, err, "/kb/int/", lv(1))
	_, err = f.svc.ListTree(f.ctx, f.other, core.ListTreeRequest{Version: at, Path: "/kb/"})
	wantForbidden(t, err, "/kb/", nil)
	_, err = f.svc.ListTree(f.ctx, f.other, core.ListTreeRequest{Version: at, Path: "/kb/secret/"})
	wantForbidden(t, err, "/kb/secret/", nil)
}

func TestPrunedMaskCopyFrom(t *testing.T) {
	f := newPrunedMaskFix(t)
	at := f.at()
	merge := []core.Op{core.OpRead, core.OpWrite, core.OpMerge}
	m0 := f.leveled(0, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: merge})
	m1 := f.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: merge})
	m2 := f.leveled(2, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: merge})
	mo := f.leveled(2, core.IssueKeyRequest{Paths: []string{"/ops/"}, Ops: merge})
	copyTo := func(c core.Caller, id, dst, src string) error {
		_, err := f.svc.WriteChanges(f.ctx, c, core.WriteChangesRequest{DraftID: id, Changes: []core.Change{
			{Path: dst, Op: core.OpAdd, CopyFrom: &core.CopySource{Path: src, Version: at}}}})
		return err
	}
	// concealed: the source is missing, not pruned
	d1 := f.open(m1, "copies")
	errMissing := copyTo(m1, d1.Draft.ID, "/kb/pub/c.json", "/kb/pub/none.json")
	wantNotFound(t, errMissing)
	for _, src := range []string{pmSecret, pmHid} {
		err := copyTo(m1, d1.Draft.ID, "/kb/pub/c.json", src)
		wantNotFound(t, err)
		if got, want := err.Error(), strings.ReplaceAll(errMissing.Error(), "/kb/pub/none.json", src); got != want {
			t.Fatalf("concealed pruned source %q, missing source %q", got, want)
		}
	}
	// not concealed: 403 with the levels; outside the key's paths: 403
	d0 := f.open(m0, "copies")
	wantForbidden(t, copyTo(m0, d0.Draft.ID, "/kb/pub/c.json", pmInt), pmInt, lv(1))
	do := f.open(mo, "copies")
	wantForbidden(t, copyTo(mo, do.Draft.ID, "/ops/c.json", pmSecret), pmSecret, nil)
	wantForbidden(t, copyTo(mo, do.Draft.ID, "/ops/c.json", pmPub), pmPub, nil)
	// nothing was written
	for _, c := range []struct {
		who core.Caller
		id  string
	}{{m1, d1.Draft.ID}, {m0, d0.Draft.ID}, {mo, do.Draft.ID}} {
		g, err := f.svc.GetDraft(f.ctx, c.who, c.id)
		must(t, err)
		if g.Rev != 0 {
			t.Fatalf("draft %s at rev %d after refused copies", c.id, g.Rev)
		}
	}
	// a source the caller may read is 410 at the pruned version
	wantCode(t, copyTo(m1, d1.Draft.ID, "/kb/pub/c.json", pmPub), apierr.VersionPruned)
	d2 := f.open(m2, "copies")
	wantCode(t, copyTo(m2, d2.Draft.ID, "/kb/secret/c.json", pmSecret), apierr.VersionPruned)
}

// The blobs row at the path's level was reclaimed while a row of the same
// content at another level still has its object (review of #161): reads
// answer from the live copy (blobMetasAt, K-2 review), as copy_from and
// diff do (blobMetas), and only when no copy is left is it 410.
func TestReclaimedLevelCopyReadsLiveCopy(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.withLevels()
	a := e.topAgent("/kb/")
	x := "kept at two levels\n"
	e.commit(a, put("/kb/pub.md", x), put("/kb/vault/a.md", x))
	e.wantStored(h(x), x, 1, 3)
	sum := h(x)
	reclaim := func(level int16) {
		t.Helper()
		_, err := e.pool.Exec(e.ctx, `UPDATE blobs SET reclaim_after = now(), reclaimed_at = now() WHERE sha256 = $1 AND level = $2`, sum[:], level)
		must(t, err)
		must(t, e.obj.Delete(e.ctx, blobKey(sum, level, 0)))
	}
	// retention reclaims the copy at /kb/pub.md's level (1); level 3 stays
	reclaim(1)

	if r := e.read(a, "main", "/kb/pub.md"); !r.Exists || r.Pruned != nil || string(r.Content) != x || r.Blob != sum || r.Level != 1 {
		t.Fatalf("single read %+v", r)
	}
	res, err := e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Files: []core.FileReadSpec{
		{Path: "/kb/pub.md"}, {Path: "/kb/pub.md", Lines: []core.LineRange{{From: 1, To: 1}}}, {Path: "/kb/vault/a.md"}}})
	must(t, err)
	if r := res.Files; r[0].Pruned != nil || string(r[0].Content) != x ||
		r[1].Pruned != nil || len(r[1].Ranges) != 1 || r[1].Ranges[0].Text != x ||
		r[2].Pruned != nil || string(r[2].Content) != x {
		t.Fatalf("batch %+v", r)
	}
	d, err := e.svc.Diff(e.ctx, a, core.DiffRequest{From: "main@0", To: "main", Prefix: "/kb/"})
	must(t, err)
	for _, de := range d.Entries {
		if de.Pruned {
			t.Fatalf("diff marks %s pruned", de.Path)
		}
	}
	if len(d.Entries) != 2 {
		t.Fatalf("diff %+v", d.Entries)
	}
	dr := e.open(a, "copy")
	e.write(a, dr.Draft.ID, 0, core.Change{Path: "/kb/c.md", Op: core.OpAdd, CopyFrom: &core.CopySource{Path: "/kb/pub.md", Version: "main"}})
	if r := e.read(a, "draft/"+dr.Draft.ID, "/kb/c.md"); r.Pruned != nil || string(r.Content) != x {
		t.Fatalf("copy %+v", r)
	}

	// no live copy left: now it is reclaimed content
	reclaim(3)
	if r := e.read(a, "main", "/kb/pub.md"); !r.Exists || r.Pruned == nil || r.Content != nil {
		t.Fatalf("read with every copy reclaimed %+v", r)
	}
}
