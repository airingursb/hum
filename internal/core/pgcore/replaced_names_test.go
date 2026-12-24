package pgcore

import (
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// A name that a change set deletes must not block the name that takes its
// place in the same change set: neither when the changes are written into a
// draft (one batch, or the delete and the add in two), nor at the merge.
func TestReplacedNames(t *testing.T) {
	type file struct{ path, content string }
	for _, c := range []struct {
		name     string
		old, new file
	}{
		{"file becomes a directory", file{"/kb/a", "1\n"}, file{"/kb/a/b", "2\n"}},
		{"directory becomes a file", file{"/kb/a/b", "1\n"}, file{"/kb/a", "2\n"}},
		{"file name changes case, up", file{"/kb/readme.md", "1\n"}, file{"/kb/README.md", "1\n"}},
		{"file name changes case, down", file{"/kb/README.md", "1\n"}, file{"/kb/readme.md", "1\n"}},
		{"directory name changes case, up", file{"/kb/docs/f", "1\n"}, file{"/kb/Docs/f", "1\n"}},
		{"directory name changes case, down", file{"/kb/Docs/f", "1\n"}, file{"/kb/docs/f", "1\n"}},
	} {
		for _, batches := range []int{1, 2} {
			t.Run(c.name+map[int]string{1: ", one batch", 2: ", two batches"}[batches], func(t *testing.T) {
				e := newEnv(t)
				e.repo("kb")
				a := e.agent("/kb/")
				e.commit(a, put(c.old.path, c.old.content), put("/kb/keep", "k\n"))
				base := h(c.old.content)
				del, add := core.Change{Path: c.old.path, Op: core.OpDelete, BaseBlob: &base}, put(c.new.path, c.new.content)
				d := e.open(a, "replace")
				rev := 0
				if batches == 1 {
					rev = e.write(a, d.Draft.ID, 0, del, add).Rev
				} else {
					rev = e.write(a, d.Draft.ID, 0, del).Rev
					rev = e.write(a, d.Draft.ID, rev, add).Rev
				}
				if _, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: rev}); err != nil {
					t.Fatalf("merge: %v", err)
				}
				if got := string(e.read(a, "main", c.new.path).Content); got != c.new.content {
					t.Fatalf("%s: %q", c.new.path, got)
				}
				if e.read(a, "main", c.old.path).Exists {
					t.Fatalf("%s is still there", c.old.path)
				}
			})
		}
	}
}
