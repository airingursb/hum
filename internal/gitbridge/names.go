package gitbridge

import (
	"fmt"
	"slices"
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
// commit of the chain core would refuse for its names, and the error
// AppendImported would give for it:
//
//   - a changed file whose path core refuses (checkName, INVALID_PATH). Core
//     normalises every path of a commit before it writes, so this wins over
//     a collision in the same commit, and the first such file in the order
//     gitbridge sends them is the one named.
//   - two names of one directory that fold alike (CASE_COLLISION). Core keeps
//     the live names of a line unique per (directory, nameFold) in two
//     indexes, pv_live_name for files and dv_live_name for directories with
//     a live file below them. A file and a directory never collide with each
//     other, nor do names in different directories: Docs/a.md next to
//     docs/b.md collides as the directories Docs and docs, not as files.
//
// Which collision core meets first, and so which name it reports, follows
// the order writeLineFiles writes a commit in (internal/core/pgcore):
//
//  1. It closes the rows of every changed or deleted file, then inserts the
//     new rows of the added and changed files in the order gitbridge sent
//     them (diff: name order, depth first). A file collides when a sibling
//     of the same fold is live at that point: one the commit leaves alone,
//     or one inserted before it.
//  2. Then the directories whose count of live children changed, deepest
//     first; within one depth those that lose children go before those that
//     gain some, each in path order. Each is closed and, if still live,
//     re-inserted on its own; it collides with a sibling of the same fold
//     that is already re-inserted, that the commit leaves alone, or that is
//     still waiting with its old live row. So a directory emptied by the
//     commit is gone before a new sibling of the same fold comes in, and
//     the one that collides always gains children.
//
// Only the directories a commit changes are walked (identical subtrees are
// skipped, as in diff). A subtree that is new as a whole is location-free
// except for its total path length, so its live count, its collisions and
// a summary of its names are kept per tree SHA (addedTree) and reused at
// any place and in any later commit it appears in.
type nameCheck struct {
	im   *importer
	fold cases.Caser
	// live is core's live_children per tree: files plus subdirectories
	// with a file below them.
	live map[core.SHA1]int
	// added is per tree what it holds when it is new as a whole.
	added map[core.SHA1]*addedInfo
}

// addedInfo is a tree taken as wholly new to the line: every file in it is
// inserted, nothing was live before. Paths in it are relative to the tree.
type addedInfo struct {
	found
	live int
	// namesOK: every relative file path passes checkName("/", rel), so
	// only the location (its segments and the total length) can make one
	// of them bad. maxLen is the longest relative file path in bytes,
	// sample one of them ("" when the tree has no file).
	namesOK bool
	maxLen  int
	sample  string
}

// collision is the name core reports (path) and the live name it meets
// (other); source paths without a trailing slash.
type collision struct {
	path, other string
	isDir       bool
}

// found is the first file collision and the first directory collision of
// a walk, in the order core would meet them.
type found struct {
	file, dir *collision
}

func (f *found) add(g found, prefix string) {
	if c := g.file.at(prefix); c != nil && (f.file == nil || fileBefore(c.path, f.file.path)) {
		f.file = c
	}
	if c := g.dir.at(prefix); c != nil && (f.dir == nil || dirBefore(c.path, f.dir.path)) {
		f.dir = c
	}
}

func (c *collision) at(prefix string) *collision {
	if c == nil || prefix == "" {
		return c
	}
	return &collision{path: prefix + c.path, other: prefix + c.other, isDir: c.isDir}
}

// fileBefore is the order gitbridge sends files in: segment by segment, in
// name order.
func fileBefore(a, b string) bool {
	for {
		i, j := strings.IndexByte(a, '/'), strings.IndexByte(b, '/')
		sa, sb := a, b
		if i >= 0 {
			sa = a[:i]
		}
		if j >= 0 {
			sb = b[:j]
		}
		if sa != sb || i < 0 || j < 0 {
			if sa != sb {
				return sa < sb
			}
			return i < 0 && j >= 0
		}
		a, b = a[i+1:], b[j+1:]
	}
}

// dirBefore is the order core updates the directories that gain children
// in (applyDirDeltas): deepest first, then by path. The ones that lose some
// go before them and never collide (see nameCheck).
func dirBefore(a, b string) bool {
	da, db := strings.Count(a, "/"), strings.Count(b, "/")
	if da != db {
		return da > db
	}
	return a < b
}

func (im *importer) newNameCheck() *nameCheck {
	return &nameCheck{im: im, fold: cases.Fold(), live: map[core.SHA1]int{}, added: map[core.SHA1]*addedInfo{}}
}

// nameFold is pgcore's nameFold (internal/core/pgcore/paths.go, 6.2):
// NFC(casefold(NFC(name))).
func (nc *nameCheck) nameFold(name string) string {
	return norm.NFC.String(nc.fold.String(norm.NFC.String(name)))
}

// commits checks the given commits in order; prev is the root tree of the
// commit before the first one (EmptyTreeSHA for a root commit, or to check
// a commit's whole tree, as for the resume commit).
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
		f, err := nc.changed(id, prev, pc.Tree, "")
		if err != nil {
			return err
		}
		if c := f.file; c != nil {
			return nc.collisionError(id, c)
		}
		if c := f.dir; c != nil {
			return nc.collisionError(id, c)
		}
		prev = pc.Tree
	}
	return nil
}

func (nc *nameCheck) entries(tree core.SHA1) ([]TreeEntry, error) {
	if tree == EmptyTreeSHA {
		return nil, nil
	}
	data, err := nc.im.cat.read(tree, "tree")
	if err != nil {
		return nil, err
	}
	es, err := ParseTree(data)
	if err != nil {
		return nil, err
	}
	// name order, the order diff sends files in (git's own order sorts a
	// tree as if its name ended in "/")
	sort.Slice(es, func(i, j int) bool { return es[i].Name < es[j].Name })
	return es, nil
}

// liveCount is core's live_children of a tree.
func (nc *nameCheck) liveCount(tree core.SHA1) (int, error) {
	if tree == EmptyTreeSHA {
		return 0, nil
	}
	if n, ok := nc.live[tree]; ok {
		return n, nil
	}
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
		k, err := nc.liveCount(e.ID)
		if err != nil {
			return 0, err
		}
		if k > 0 {
			n++
		}
	}
	nc.live[tree] = n
	return n, nil
}

// side is one name of a directory before and after a commit.
type side struct {
	name             string
	oldLive, newLive int  // live_children when a directory, else 0
	file, changed    bool // a file after the commit; core inserts it anew
}

// changed walks directory dir (source path ending in "/", "" for the root)
// from tree old to tree cur within commit. It returns INVALID_PATH for the
// first changed file core refuses, else the first collisions core meets.
func (nc *nameCheck) changed(commit, old, cur core.SHA1, dir string) (found, error) {
	if old == cur {
		return found{}, nil
	}
	if old == EmptyTreeSHA {
		a, err := nc.addedAt(commit, cur, dir)
		if err != nil {
			return found{}, err
		}
		var f found
		f.add(a.found, dir)
		return f, nil
	}
	eo, err := nc.entries(old)
	if err != nil {
		return found{}, fmt.Errorf("gitbridge: commit %s: %w", Hex(commit), err)
	}
	en, err := nc.entries(cur)
	if err != nil {
		return found{}, fmt.Errorf("gitbridge: commit %s: %w", Hex(commit), err)
	}
	var f found
	var sides []side
	live := 0
	// merge the two name-ordered lists
	for i, j := 0, 0; i < len(eo) || j < len(en); {
		var x, y *TreeEntry
		switch {
		case j == len(en) || (i < len(eo) && eo[i].Name < en[j].Name):
			x, i = &eo[i], i+1
		case i == len(eo) || en[j].Name < eo[i].Name:
			y, j = &en[j], j+1
		default:
			x, y, i, j = &eo[i], &en[j], i+1, j+1
		}
		s := side{name: y.nameOr(x)}
		xTree, yTree := x != nil && x.Mode == ModeTree, y != nil && y.Mode == ModeTree
		if xTree {
			if s.oldLive, err = nc.liveCount(x.ID); err != nil {
				return found{}, err
			}
		}
		switch {
		case yTree && xTree:
			sub, err := nc.changed(commit, x.ID, y.ID, dir+s.name+"/")
			if err != nil {
				return found{}, err
			}
			f.add(sub, "")
			if s.newLive, err = nc.liveCount(y.ID); err != nil {
				return found{}, err
			}
		case yTree:
			a, err := nc.addedAt(commit, y.ID, dir+s.name+"/")
			if err != nil {
				return found{}, err
			}
			f.add(a.found, dir+s.name+"/")
			s.newLive = a.live
		case y != nil:
			s.file, s.changed = true, x == nil || *x != *y
			if s.changed {
				if err := nc.im.nameError(commit, dir+s.name); err != nil {
					return found{}, err
				}
			}
		}
		if s.file || s.newLive > 0 {
			live++
		}
		sides = append(sides, s)
	}
	nc.live[cur] = live
	f.add(nc.collide(sides), dir)
	return f, nil
}

func (e *TreeEntry) nameOr(o *TreeEntry) string {
	if e != nil {
		return e.Name
	}
	return o.Name
}

// collide finds, among the names of one directory in name order, the first
// file and the first directory core would refuse (see nameCheck), as names
// relative to the directory.
func (nc *nameCheck) collide(sides []side) found {
	var files, dirs []side
	for _, s := range sides {
		if s.file {
			files = append(files, s)
		}
		if s.oldLive > 0 || s.newLive > 0 {
			dirs = append(dirs, s)
		}
	}
	var f found
	for _, g := range nc.groups(files) {
		// the first inserted name meets a name left alone; failing that,
		// the second inserted one meets the first
		var stayed, ins []string
		for _, s := range g {
			if s.changed {
				ins = append(ins, s.name)
			} else {
				stayed = append(stayed, s.name)
			}
		}
		var c *collision
		switch {
		case len(ins) > 0 && len(stayed) > 0:
			c = &collision{path: ins[0], other: stayed[0]}
		case len(ins) > 1:
			c = &collision{path: ins[1], other: ins[0]}
		}
		// Single names of one directory, so plain name order is the send
		// order here; across directories found.add orders by fileBefore.
		if c != nil && (f.file == nil || c.path < f.file.path) {
			f.file = c
		}
	}
	for _, g := range nc.groups(dirs) {
		// the order core reaches them in: those that lose children first
		slices.SortStableFunc(g, func(a, b side) int {
			la, lb := a.newLive < a.oldLive, b.newLive < b.oldLive
			switch {
			case la == lb:
				return 0
			case la:
				return -1
			}
			return 1
		})
	group:
		for k, s := range g {
			if s.newLive == 0 || s.newLive == s.oldLive {
				continue // not re-inserted
			}
			for l, o := range g {
				if (l < k && o.newLive > 0) || (l > k && o.oldLive > 0) {
					c := &collision{path: s.name, other: o.name, isDir: true}
					if f.dir == nil || c.path < f.dir.path {
						f.dir = c
					}
					break group
				}
			}
		}
	}
	return f
}

// groups is the runs of two or more sides whose names fold alike, each in
// name order.
func (nc *nameCheck) groups(ss []side) [][]side {
	if len(ss) < 2 {
		return nil
	}
	byFold := map[string][]side{}
	var order []string
	for _, s := range ss {
		k := nc.nameFold(s.name)
		if _, ok := byFold[k]; !ok {
			order = append(order, k)
		}
		byFold[k] = append(byFold[k], s)
	}
	var out [][]side
	for _, k := range order {
		if len(byFold[k]) > 1 {
			out = append(out, byFold[k])
		}
	}
	return out
}

// addedAt is tree as wholly new at directory dir of commit: the files core
// would refuse there are found first (INVALID_PATH), then its cached
// collisions apply as they are, relative to dir.
func (nc *nameCheck) addedAt(commit, tree core.SHA1, dir string) (*addedInfo, error) {
	a, err := nc.addedTree(commit, tree)
	if err != nil {
		return nil, err
	}
	if a.sample == "" {
		return a, nil
	}
	// Every relative path is fine on its own, so only the place matters:
	// the segments of dir (checked with one file below it) and the length.
	if a.namesOK && checkName(nc.im.prefix, dir+a.sample) == "" && len(nc.im.prefix)+len(dir)+a.maxLen <= maxPathBytes {
		return a, nil
	}
	if err := nc.namesAt(commit, tree, dir); err != nil {
		return nil, err
	}
	return a, nil
}

// namesAt checks every file of tree at dir in order, for a tree whose
// summary cannot rule out a bad name there.
func (nc *nameCheck) namesAt(commit, tree core.SHA1, dir string) error {
	es, err := nc.entries(tree)
	if err != nil {
		return err
	}
	for _, e := range es {
		if e.Mode == ModeTree {
			if err := nc.namesAt(commit, e.ID, dir+e.Name+"/"); err != nil {
				return err
			}
			continue
		}
		if err := nc.im.nameError(commit, dir+e.Name); err != nil {
			return err
		}
	}
	return nil
}

// addedTree is addedInfo for tree, read once per tree SHA over the chain.
func (nc *nameCheck) addedTree(commit, tree core.SHA1) (*addedInfo, error) {
	if a, ok := nc.added[tree]; ok {
		return a, nil
	}
	es, err := nc.entries(tree)
	if err != nil {
		return nil, fmt.Errorf("gitbridge: commit %s: %w", Hex(commit), err)
	}
	a := &addedInfo{namesOK: true}
	sides := make([]side, 0, len(es))
	for _, e := range es {
		s := side{name: e.Name}
		rel := e.Name
		if e.Mode == ModeTree {
			sub, err := nc.addedTree(commit, e.ID)
			if err != nil {
				return nil, err
			}
			s.newLive = sub.live
			a.add(sub.found, e.Name+"/")
			if sub.sample == "" {
				sides = append(sides, s)
				continue
			}
			a.namesOK = a.namesOK && sub.namesOK
			rel = e.Name + "/" + sub.sample
			if n := len(e.Name) + 1 + sub.maxLen; n > a.maxLen {
				a.maxLen = n
			}
		} else {
			s.file, s.changed = true, true
			if len(e.Name) > a.maxLen {
				a.maxLen = len(e.Name)
			}
		}
		// the name as one segment; a directory only counts with a file below
		if checkName("/", e.Name) != "" {
			a.namesOK = false
		}
		if a.sample == "" {
			a.sample = rel
		}
		if s.file || s.newLive > 0 {
			a.live++
		}
		sides = append(sides, s)
	}
	a.add(nc.collide(sides), "")
	nc.added[tree] = a
	nc.live[tree] = a.live
	return a, nil
}

// collisionError is CASE_COLLISION for collision c met in commit, as
// AppendImported reports it: Path is the name whose new row met the other's
// live row. OtherPath is that other name (core's import leaves it empty;
// its drafts fill it).
func (nc *nameCheck) collisionError(commit core.SHA1, c *collision) error {
	full, fullOther := nc.im.prefix+c.path, nc.im.prefix+c.other
	what := "path"
	if c.isDir {
		what = "directory"
		full, fullOther = full+"/", fullOther+"/"
	}
	return &core.Error{Code: apierr.CaseCollision,
		Message: fmt.Sprintf("commit %s: %s %+q differs from %+q only by case (case_collision); rename one of them in the source repo",
			Hex(commit), what, c.path, c.other),
		Details: &core.CollisionDetails{Path: full, OtherPath: fullOther}}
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
