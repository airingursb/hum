package gitbridge

import (
	"sort"
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// FileEntry is a file in a Tree: its git mode and object id (the blob id, or
// for a gitlink the submodule commit id).
type FileEntry struct {
	Mode uint32
	ID   core.SHA1
}

type dirNode struct {
	files map[string]FileEntry
	dirs  map[string]*dirNode
	id    core.SHA1
	n     int
	dirty bool
}

func newDir() *dirNode {
	return &dirNode{files: map[string]FileEntry{}, dirs: map[string]*dirNode{}, dirty: true}
}

// Tree is an in-memory git tree of one repo, updated file by file. Only
// directories on changed paths are re-hashed (12.4 step 3). Paths are
// repo-relative and use "/" ("docs/a.md"). Empty directories vanish, as in git.
type Tree struct {
	root *dirNode
}

// NewTree returns an empty tree.
func NewTree() *Tree { return &Tree{root: newDir()} }

func splitPath(p string) []string { return strings.Split(p, "/") }

// Get returns the entry at path.
func (t *Tree) Get(path string) (FileEntry, bool) {
	segs := splitPath(path)
	d := t.root
	for _, s := range segs[:len(segs)-1] {
		d = d.dirs[s]
		if d == nil {
			return FileEntry{}, false
		}
	}
	e, ok := d.files[segs[len(segs)-1]]
	return e, ok
}

// Set puts a file at path, replacing a file or a whole directory of the same
// name, and turning file ancestors into directories.
func (t *Tree) Set(path string, e FileEntry) {
	segs := splitPath(path)
	d := t.root
	d.dirty = true
	for _, s := range segs[:len(segs)-1] {
		delete(d.files, s)
		next := d.dirs[s]
		if next == nil {
			next = newDir()
			d.dirs[s] = next
		}
		next.dirty = true
		d = next
	}
	name := segs[len(segs)-1]
	delete(d.dirs, name)
	d.files[name] = e
}

// Delete removes the file at path (no-op if absent) and prunes directories
// left empty.
func (t *Tree) Delete(path string) {
	segs := splitPath(path)
	stack := []*dirNode{t.root}
	d := t.root
	for _, s := range segs[:len(segs)-1] {
		d = d.dirs[s]
		if d == nil {
			return
		}
		stack = append(stack, d)
	}
	name := segs[len(segs)-1]
	if _, ok := d.files[name]; !ok {
		return
	}
	delete(d.files, name)
	for i := len(stack) - 1; i >= 0; i-- {
		stack[i].dirty = true
		if i > 0 && len(stack[i].files) == 0 && len(stack[i].dirs) == 0 {
			delete(stack[i-1].dirs, segs[i-1])
		}
	}
}

// Len returns the number of files.
func (t *Tree) Len() int {
	n := 0
	t.Walk(func(string, FileEntry) { n++ })
	return n
}

// Walk visits every file in path order.
func (t *Tree) Walk(fn func(path string, e FileEntry)) {
	var walk func(prefix string, d *dirNode)
	walk = func(prefix string, d *dirNode) {
		names := make([]string, 0, len(d.files)+len(d.dirs))
		for n := range d.files {
			names = append(names, n)
		}
		for n := range d.dirs {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			if e, ok := d.files[n]; ok {
				fn(prefix+n, e)
			} else {
				walk(prefix+n+"/", d.dirs[n])
			}
		}
	}
	walk("", t.root)
}

// Files returns a copy of all files keyed by path.
func (t *Tree) Files() map[string]FileEntry {
	m := map[string]FileEntry{}
	t.Walk(func(p string, e FileEntry) { m[p] = e })
	return m
}

// TreeObject is a tree object (re)computed by Hash. Dir is the repo-relative
// directory with a trailing "/", "" for the root.
type TreeObject struct {
	Dir     string
	ID      core.SHA1
	Data    []byte
	Entries int
}

// Hash returns the root tree id and the tree objects that had to be
// recomputed since the last call (children before parents, root last).
func (t *Tree) Hash() (core.SHA1, []TreeObject) {
	var out []TreeObject
	var hash func(prefix string, d *dirNode)
	hash = func(prefix string, d *dirNode) {
		if !d.dirty {
			return
		}
		entries := make([]TreeEntry, 0, len(d.files)+len(d.dirs))
		for n, e := range d.files {
			entries = append(entries, TreeEntry{Name: n, Mode: e.Mode, ID: e.ID})
		}
		for n, sub := range d.dirs {
			hash(prefix+n+"/", sub)
			entries = append(entries, TreeEntry{Name: n, Mode: ModeTree, ID: sub.id})
		}
		data := EncodeTree(entries)
		d.id = HashObject("tree", data)
		d.n = len(entries)
		d.dirty = false
		out = append(out, TreeObject{Dir: prefix, ID: d.id, Data: data, Entries: d.n})
	}
	hash("", t.root)
	return t.root.id, out
}

// Diff lists paths whose entry differs between a and b (added, removed or
// changed), sorted.
func Diff(a, b map[string]FileEntry) []string {
	var out []string
	for p, ea := range a {
		if eb, ok := b[p]; !ok || eb != ea {
			out = append(out, p)
		}
	}
	for p := range b {
		if _, ok := a[p]; !ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}
