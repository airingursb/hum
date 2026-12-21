package pgcore

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// The paged walk over the path registry (treepage.go) must list exactly what
// the full listing (listDir) lists, at every version, page size and key scope,
// including names that sort between a directory and its own subtree.
func TestListTreePagesMatchFullListing(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	del := func(p, content string) core.Change {
		return core.Change{Path: p, Op: core.OpDelete, BaseBlob: ptr(h(content))}
	}
	// "c" is a directory; "c-1", "c.md", "c0" and "c!" sort around its subtree "c/...".
	e.commit(a, put("/kb/d/c/x", "x"), put("/kb/d/c/y/z", "z"), put("/kb/d/c-1", "1"), put("/kb/d/c.md", "m"),
		put("/kb/d/c0", "0"), put("/kb/d/c!", "!"), put("/kb/d/b", "b"), put("/kb/d/é", "e"), put("/kb/d/sub/s", "s"))
	e.commit(a, del("/kb/d/c.md", "m"), put("/kb/d/a", "a"))
	e.commit(a, del("/kb/d/sub/s", "s")) // empties sub/: it stops being listed
	e.commit(a, put("/kb/d/c.md", "m2"), put("/kb/d/sub2/t", "t"))
	for i := 0; i < 12; i++ {
		e.commit(a, put(fmt.Sprintf("/kb/d/f%02d", i), "f"))
	}
	e.commit(a, del("/kb/d/c/x", "x"), del("/kb/d/c/y/z", "z")) // c/ gone too
	// registered but never merged: a draft that stays open
	d := e.open(a, "pending")
	e.write(a, d.Draft.ID, 0, put("/kb/d/pending", "p"), put("/kb/d/c/pending", "p"))

	scoped, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/d/c/", "/kb/d/f00"}, Ops: []core.Op{core.OpRead}})
	head := int64(17)
	for _, who := range []struct {
		name string
		c    core.Caller
	}{{"full", a}, {"scoped", scoped}} {
		for seq := int64(1); seq <= head; seq++ {
			version := fmt.Sprintf("main@%d", seq)
			v, err := e.svc.openView(e.ctx, e.svc.pool, who.c, version)
			must(t, err)
			ra, err := e.svc.readAuth(e.ctx, who.c)
			must(t, err)
			want, err := e.svc.listDir(e.ctx, ra, v, "/kb/d/", 1)
			must(t, err)
			for _, limit := range []int{1, 2, 3, 7, 100} {
				var got []core.TreeEntry
				cursor := ""
				for pages := 0; ; pages++ {
					if pages > 50 {
						t.Fatalf("%s %s limit %d: paging does not end", who.name, version, limit)
					}
					p, err := e.svc.ListTree(e.ctx, who.c, core.ListTreeRequest{Path: "/kb/d/", Version: version, Page: core.Page{Limit: limit, Cursor: cursor}})
					must(t, err)
					if len(p.Entries) > limit || (p.NextCursor != "" && len(p.Entries) != limit) {
						t.Fatalf("%s %s limit %d: page of %d, next %q", who.name, version, limit, len(p.Entries), p.NextCursor)
					}
					got = append(got, p.Entries...)
					if p.NextCursor == "" {
						break
					}
					cursor = p.NextCursor
				}
				if len(want) == 0 {
					want = nil
				}
				if len(got) == 0 {
					got = nil
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s %s limit %d:\n got %v\nwant %v", who.name, version, limit, names(got), names(want))
				}
			}
		}
	}
	// spot check what the head looks like, so the comparison above is not vacuous
	p, err := e.svc.ListTree(e.ctx, a, core.ListTreeRequest{Path: "/kb/d/"})
	must(t, err)
	wantHead := []string{"a", "b", "c!", "c-1", "c.md", "c0", "f00", "f01", "f02", "f03", "f04", "f05", "f06", "f07", "f08", "f09", "f10", "f11", "sub2", "é"}
	if !reflect.DeepEqual(names(p.Entries), wantHead) || p.Entries[4].Size != 2 || p.Entries[18].Type != core.EntryDir {
		t.Fatalf("head %v", p.Entries)
	}
	p, err = e.svc.ListTree(e.ctx, scoped, core.ListTreeRequest{Path: "/kb/d/", Version: "main@5"})
	must(t, err)
	if !reflect.DeepEqual(names(p.Entries), []string{"c", "f00"}) {
		t.Fatalf("scoped %v", names(p.Entries))
	}
}

func names(es []core.TreeEntry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Name)
	}
	return out
}
