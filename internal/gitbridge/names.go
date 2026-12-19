package gitbridge

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Path limits of core (6.2), as in pgcore.
const (
	maxPathBytes    = 4096
	maxSegmentBytes = 255
)

// checkName returns why core would refuse the file path prefix+path ("" if
// it would not). prefix is the repo prefix ("/hum/"), path the slash-
// separated path inside the source tree.
//
// It mirrors pgcore normPath (internal/core/pgcore/paths.go) rule by rule,
// in the same order and with the same reasons, so an import can refuse a
// source repo before it writes anything instead of failing in
// AppendImported halfway through the history. When normPath's rules change,
// the contract test in tests/importnames fails until this is updated.
//
// One rule is gitbridge's own and comes last: a name core would accept but
// store NFC-normalised gets "not_nfc", because the stored tree would no
// longer hash to the source commit's tree.
func checkName(prefix, path string) string {
	p := prefix + path
	if !utf8.ValidString(p) {
		return "control_char"
	}
	n := norm.NFC.String(p)
	if !strings.HasPrefix(n, "/") || strings.HasSuffix(n, "/") {
		return "empty_segment"
	}
	if len(n) > maxPathBytes {
		return "too_long"
	}
	for _, seg := range strings.Split(n[1:], "/") {
		switch {
		case seg == "":
			return "empty_segment"
		case seg == "..", seg == ".":
			return "dotdot"
		case len(seg) > maxSegmentBytes:
			return "segment_too_long"
		case strings.EqualFold(seg, ".git"):
			return "reserved"
		case strings.ContainsRune(seg, '\\'):
			return "backslash"
		}
		for _, r := range seg {
			if unicode.IsControl(r) {
				return "control_char"
			}
		}
	}
	if n != p {
		return "not_nfc"
	}
	return ""
}

// nameCheck finds, before the import writes anything (12.2), the first
// commit of the chain core would refuse for its names:
//
//   - a file path core refuses (checkName, INVALID_PATH). A file's full path
//     decides, as in core: a directory is checked only through the paths of
//     the files under it, so the reason is the one AppendImported would give.
//   - two names of one directory that fold alike (CASE_COLLISION). Core keeps
//     the live names of a line unique per (directory, nameFold) in two
//     indexes, pv_live_name for files and dv_live_name for directories with
//     a live file below them, and AppendImported fails on them. A file and a
//     directory never collide with each other, nor do names in different
//     directories: Docs/a.md next to docs/b.md collides as the directories
//     Docs and docs, not as files.
//
// Since every commit's whole tree is the line's state after that commit, a
// collision in a commit's tree is exactly a collision core would hit when
// appending it. Within one commit an INVALID_PATH wins, as core normalises
// every path before it writes.
//
// Both rules only look at one tree object and its location, so each
// (tree, location) pair is read and checked once over the whole chain; the
// location is part of the key because the total path length depends on it.
// Over a chain that is O(entries of the distinct (tree, location) pairs),
// the same reads #122's check already did.
type nameCheck struct {
	im   *importer
	fold cases.Caser
	// seen maps a checked (tree, location) to whether a file is below it,
	// i.e. whether core would count it as a live directory.
	seen map[nameCheckKey]bool
	// first collisions met in the commit being checked, and its root tree
	fileColl, dirColl *collision
	curRoot           core.SHA1
}

type nameCheckKey struct {
	tree   core.SHA1
	prefix string
}

// collision is two names of directory dir (source path with a trailing
// slash, "" for the root) that fold alike; a < b in byte order.
type collision struct {
	dir   string
	a, b  string
	isDir bool
}

func (im *importer) newNameCheck() *nameCheck {
	return &nameCheck{im: im, fold: cases.Fold(), seen: map[nameCheckKey]bool{}}
}

// nameFold is pgcore's nameFold (internal/core/pgcore/paths.go, 6.2):
// NFC(casefold(NFC(name))).
func (nc *nameCheck) nameFold(name string) string {
	return norm.NFC.String(nc.fold.String(norm.NFC.String(name)))
}

// siblings records the first pair among names (the files, or the live
// directories, of directory dir) that fold alike.
func (nc *nameCheck) siblings(dir string, names []string, isDir bool) {
	if len(names) < 2 || (isDir && nc.dirColl != nil) || (!isDir && nc.fileColl != nil) {
		return
	}
	byFold := make(map[string]string, len(names))
	for _, n := range names {
		f := nc.nameFold(n)
		o, ok := byFold[f]
		if !ok {
			byFold[f] = n
			continue
		}
		c := &collision{dir: dir, a: o, b: n, isDir: isDir}
		if c.b < c.a {
			c.a, c.b = c.b, c.a
		}
		if isDir {
			nc.dirColl = c
		} else {
			nc.fileColl = c
		}
		return
	}
}

// files checks a tree already loaded into t (the resume commit, which
// loadTree has just read), without reading any tree again.
func (nc *nameCheck) files(commit core.SHA1, t *Tree) error {
	var err error
	t.Walk(func(p string, _ FileEntry) {
		if err == nil {
			err = nc.im.nameError(commit, p)
		}
	})
	if err != nil {
		return err
	}
	nc.fileColl, nc.dirColl = nil, nil
	var walk func(prefix string, d *dirNode)
	walk = func(prefix string, d *dirNode) {
		files := make([]string, 0, len(d.files))
		for n := range d.files {
			files = append(files, n)
		}
		dirs := make([]string, 0, len(d.dirs))
		for n := range d.dirs {
			dirs = append(dirs, n)
		}
		sort.Strings(files)
		sort.Strings(dirs)
		for _, n := range dirs {
			walk(prefix+n+"/", d.dirs[n])
		}
		nc.siblings(prefix, files, false)
		nc.siblings(prefix, dirs, true) // the model keeps no empty directory
	}
	walk("", t.root)
	return nc.collisionError(commit, EmptyTreeSHA)
}

// commits checks every tree of the given commits; prev is the root tree of
// the commit before the first one (EmptyTreeSHA for a root commit).
func (nc *nameCheck) commits(prev core.SHA1, ids []core.SHA1) error {
	for _, id := range ids {
		raw, err := nc.im.cat.read(id, "commit")
		if err != nil {
			return err
		}
		pc, err := ParseCommit(raw)
		if err != nil {
			return fmt.Errorf("gitbridge: commit %s: %w", Hex(id), err)
		}
		nc.fileColl, nc.dirColl, nc.curRoot = nil, nil, pc.Tree
		if _, err := nc.tree(id, pc.Tree, ""); err != nil {
			return err
		}
		if err := nc.collisionError(id, prev); err != nil {
			return err
		}
		prev = pc.Tree
	}
	return nil
}

// tree checks a tree at location prefix and reports whether a file is below
// it.
func (nc *nameCheck) tree(commit, tree core.SHA1, prefix string) (bool, error) {
	k := nameCheckKey{tree, prefix}
	if tree == EmptyTreeSHA {
		return false, nil
	}
	if live, ok := nc.seen[k]; ok {
		return live, nil
	}
	data, err := nc.im.cat.read(tree, "tree")
	if err != nil {
		return false, err
	}
	es, err := ParseTree(data)
	if err != nil {
		return false, fmt.Errorf("gitbridge: commit %s: %w", Hex(commit), err)
	}
	var files, dirs []string
	for _, e := range es {
		p := prefix + e.Name
		if e.Mode == ModeTree {
			live, err := nc.tree(commit, e.ID, p+"/")
			if err != nil {
				return false, err
			}
			if live {
				dirs = append(dirs, e.Name)
			}
			continue
		}
		if err := nc.im.nameError(commit, p); err != nil {
			return false, err
		}
		files = append(files, e.Name)
	}
	nc.siblings(prefix, files, false)
	nc.siblings(prefix, dirs, true)
	live := len(files) > 0 || len(dirs) > 0
	nc.seen[k] = live
	return live, nil
}

// collisionError is CASE_COLLISION for the collision met in commit (if
// any), built as AppendImported builds it: core writes a commit's files
// before its directories, so a file collision wins over a directory one.
//
// Details.Path is the name core reports, the one whose new row meets the
// other's live row. Core re-inserts a file the commit adds or changes and a
// directory whose count of live children changes; one that stays as it was
// in prev (the parent's root tree) keeps its live row. So when one of the
// two stayed, the other is reported. When both are re-inserted:
//
//   - files: core first closes the old rows of all changed files, then
//     inserts in path order, so the later name in byte order is reported;
//   - directories: core closes and re-inserts one directory at a time,
//     siblings in path order, so the earlier name a is reported when the
//     later b was already live in prev (a meets b's old row), else b.
//
// OtherPath is the other name (core's import leaves it empty; its drafts
// fill it). Only this error path reads prev.
func (nc *nameCheck) collisionError(commit, prev core.SHA1) error {
	c := nc.fileColl
	if c == nil {
		c = nc.dirColl
	}
	if c == nil {
		return nil
	}
	path, other := c.b, c.a
	a, b, err := nc.before(prev, c)
	if err != nil {
		return err
	}
	switch {
	case b.stayed && !a.stayed:
		path, other = c.a, c.b
	case c.isDir && !a.stayed && !b.stayed && b.live:
		// Directories are closed and re-opened one at a time: a goes
		// first and meets b's old row, still live.
		path, other = c.a, c.b
	}
	src, srcOther := c.dir+path, c.dir+other
	full, fullOther := nc.im.prefix+src, nc.im.prefix+srcOther
	what := "path"
	if c.isDir {
		what = "directory"
		full, fullOther = full+"/", fullOther+"/"
	}
	return &core.Error{Code: apierr.CaseCollision,
		Message: fmt.Sprintf("commit %s: %s %+q differs from %+q only by case (case_collision); rename one of them in the source repo",
			Hex(commit), what, src, srcOther),
		Details: &core.CollisionDetails{Path: full, OtherPath: fullOther}}
}

// prior is what prev held under one name of a collision.
type prior struct {
	live   bool // a file, or a directory with a file below it
	stayed bool // live and core leaves its row alone in this commit
}

// before reports, for each name of c, what prev held under it: whether it
// was live, and whether it stayed as it is now (the same file entry, or a
// directory with the same number of live children).
func (nc *nameCheck) before(prev core.SHA1, c *collision) (prior, prior, error) {
	if prev == EmptyTreeSHA {
		return prior{}, prior{}, nil
	}
	cur, err := nc.dirAt(nc.curRoot, c.dir)
	if err != nil || cur == nil {
		return prior{}, prior{}, err
	}
	old, err := nc.dirAt(prev, c.dir)
	if err != nil || old == nil {
		return prior{}, prior{}, err
	}
	get := func(name string) (prior, error) {
		y, ok := old[name]
		if !ok || (y.Mode == ModeTree) != c.isDir {
			return prior{}, nil
		}
		x := cur[name]
		if !c.isDir {
			return prior{live: true, stayed: x == y}, nil
		}
		ny, err := nc.liveChildren(y.ID)
		if err != nil || ny == 0 {
			return prior{}, err
		}
		if x.ID == y.ID {
			return prior{live: true, stayed: true}, nil
		}
		nx, err := nc.liveChildren(x.ID)
		return prior{live: true, stayed: nx == ny}, err
	}
	a, err := get(c.a)
	if err != nil {
		return prior{}, prior{}, err
	}
	b, err := get(c.b)
	return a, b, err
}

func (nc *nameCheck) entries(tree core.SHA1) ([]TreeEntry, error) {
	if tree == EmptyTreeSHA {
		return nil, nil
	}
	data, err := nc.im.cat.read(tree, "tree")
	if err != nil {
		return nil, err
	}
	return ParseTree(data)
}

// dirAt is the entries of directory dir (source path with a trailing slash,
// "" for the root) under root, nil when root has no such directory.
func (nc *nameCheck) dirAt(root core.SHA1, dir string) (map[string]TreeEntry, error) {
	id := root
	if dir != "" {
		for _, seg := range strings.Split(strings.TrimSuffix(dir, "/"), "/") {
			es, err := nc.entries(id)
			if err != nil {
				return nil, err
			}
			found := false
			for _, e := range es {
				if e.Name == seg && e.Mode == ModeTree {
					id, found = e.ID, true
					break
				}
			}
			if !found {
				return nil, nil
			}
		}
	}
	es, err := nc.entries(id)
	if err != nil {
		return nil, err
	}
	m := make(map[string]TreeEntry, len(es))
	for _, e := range es {
		m[e.Name] = e
	}
	return m, nil
}

// liveChildren is core's dir_versions.live_children of a directory: its
// files and its subdirectories with a file below them.
func (nc *nameCheck) liveChildren(tree core.SHA1) (int, error) {
	es, err := nc.entries(tree)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range es {
		if e.Mode != ModeTree {
			n++
			continue
		}
		k, err := nc.liveChildren(e.ID)
		if err != nil {
			return 0, err
		}
		if k > 0 {
			n++
		}
	}
	return n, nil
}

// nameError is INVALID_PATH for file p of commit when core would refuse it,
// naming the commit and the source path with escapes visible.
func (im *importer) nameError(commit core.SHA1, p string) error {
	reason := checkName(im.prefix, p)
	if reason == "" {
		return nil
	}
	return &core.Error{Code: apierr.InvalidPath,
		Message: fmt.Sprintf("commit %s: path %+q %s (%s); rename it in the source repo", Hex(commit), p, nameReasonText[reason], reason),
		Details: &core.InvalidPathDetails{Path: im.prefix + p, Reason: reason}}
}

// nameReasonText is the human part of the INVALID_PATH message per reason.
var nameReasonText = map[string]string{
	"control_char":     "is not valid UTF-8 or contains a control character",
	"empty_segment":    "has an empty segment",
	"too_long":         "is longer than 4096 bytes",
	"dotdot":           "contains . or ..",
	"segment_too_long": "has a segment longer than 255 bytes",
	"reserved":         "has a .git segment, which is reserved",
	"backslash":        "contains a backslash",
	"not_nfc":          "is not Unicode NFC",
}
