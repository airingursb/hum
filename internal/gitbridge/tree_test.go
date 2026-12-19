package gitbridge

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
)

// writeTreeViaGit builds the same tree with `git update-index` + `git
// write-tree` in a scratch repo.
func writeTreeViaGit(t *testing.T, dir string, files map[string]FileEntry) string {
	t.Helper()
	gitIn(t, dir, nil, "", "read-tree", "--empty")
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var in strings.Builder
	for _, p := range paths {
		e := files[p]
		fmt.Fprintf(&in, "%06o %s\t%s\n", e.Mode, Hex(e.ID), p)
	}
	if len(paths) > 0 {
		gitIn(t, dir, []byte(in.String()), "", "update-index", "--add", "--index-info")
	}
	return gitIn(t, dir, nil, "", "write-tree", "--missing-ok")
}

func TestTreeMatchesWriteTree(t *testing.T) {
	r := newTestRepo(t)
	rng := rand.New(rand.NewSource(1))
	names := []string{"a", "a.b", "a-b", "a0", "b", "Z", "dir", "dir.x", "é"}
	modes := []uint32{ModeFile, ModeExec, ModeSymlink, ModeGitlink}
	tree := NewTree()
	want := map[string]FileEntry{}
	for step := 0; step < 300; step++ {
		depth := 1 + rng.Intn(3)
		segs := make([]string, depth)
		for i := range segs {
			segs[i] = names[rng.Intn(len(names))]
		}
		p := strings.Join(segs, "/")
		if rng.Intn(4) == 0 {
			tree.Delete(p)
			delete(want, p)
		} else {
			e := FileEntry{Mode: modes[rng.Intn(len(modes))], ID: HashObject("blob", []byte(fmt.Sprint(step)))}
			tree.Set(p, e)
			// Mirror git's file/dir replacement in the expected map.
			for q := range want {
				if strings.HasPrefix(q, p+"/") || strings.HasPrefix(p, q+"/") {
					delete(want, q)
				}
			}
			want[p] = e
		}
		if step%25 == 0 || step == 299 {
			got, _ := tree.Hash()
			if g := writeTreeViaGit(t, r.dir, want); Hex(got) != g {
				t.Fatalf("step %d: tree %s, git write-tree %s", step, Hex(got), g)
			}
			if len(tree.Files()) != len(want) {
				t.Fatalf("step %d: %d files, want %d", step, len(tree.Files()), len(want))
			}
		}
	}
}

func TestTreeHashOnlyChangedDirs(t *testing.T) {
	tr := NewTree()
	e := FileEntry{Mode: ModeFile, ID: HashObject("blob", []byte("x"))}
	tr.Set("a/b/c.txt", e)
	tr.Set("d/e.txt", e)
	tr.Hash()
	tr.Set("a/b/f.txt", e)
	_, objs := tr.Hash()
	var dirs []string
	for _, o := range objs {
		dirs = append(dirs, o.Dir)
	}
	if strings.Join(dirs, ",") != "a/b/,a/," {
		t.Fatalf("recomputed %q", dirs)
	}
	tr.Delete("d/e.txt")
	root, objs := tr.Hash()
	if len(objs) != 1 || objs[0].Dir != "" || objs[0].Entries != 1 {
		t.Fatalf("after delete: %+v", objs)
	}
	if _, ok := tr.Get("d/e.txt"); ok {
		t.Fatal("deleted file still there")
	}
	tr.Delete("a/b/c.txt")
	tr.Delete("a/b/f.txt")
	if root2, _ := tr.Hash(); root2 != EmptyTreeSHA || root2 == root {
		t.Fatalf("empty tree expected, got %s", Hex(root2))
	}
}
