package gitbridge

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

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

// nameCheck finds the first file path of the chain core would refuse (see
// checkName) before the import writes anything (12.2). A file's full path
// decides, as in core: a directory is checked only through the paths of the
// files under it, so the reason is the one AppendImported would give. Each
// (tree, location) pair is read once over the whole chain; the location is
// part of the key because the total length depends on it.
type nameCheck struct {
	im   *importer
	seen map[nameCheckKey]bool
}

type nameCheckKey struct {
	tree   core.SHA1
	prefix string
}

func (im *importer) newNameCheck() *nameCheck {
	return &nameCheck{im: im, seen: map[nameCheckKey]bool{}}
}

// files checks the files of a tree already loaded into t (the resume commit,
// which loadTree has just read), without reading any tree again.
func (nc *nameCheck) files(commit core.SHA1, t *Tree) error {
	var err error
	t.Walk(func(p string, _ FileEntry) {
		if err == nil {
			err = nc.im.nameError(commit, p)
		}
	})
	return err
}

// commits checks every tree of the given commits.
func (nc *nameCheck) commits(ids []core.SHA1) error {
	for _, id := range ids {
		raw, err := nc.im.cat.read(id, "commit")
		if err != nil {
			return err
		}
		pc, err := ParseCommit(raw)
		if err != nil {
			return fmt.Errorf("gitbridge: commit %s: %w", Hex(id), err)
		}
		if err := nc.tree(id, pc.Tree, ""); err != nil {
			return err
		}
	}
	return nil
}

func (nc *nameCheck) tree(commit, tree core.SHA1, prefix string) error {
	k := nameCheckKey{tree, prefix}
	if tree == EmptyTreeSHA || nc.seen[k] {
		return nil
	}
	nc.seen[k] = true
	data, err := nc.im.cat.read(tree, "tree")
	if err != nil {
		return err
	}
	es, err := ParseTree(data)
	if err != nil {
		return fmt.Errorf("gitbridge: commit %s: %w", Hex(commit), err)
	}
	for _, e := range es {
		p := prefix + e.Name
		if e.Mode == ModeTree {
			if err := nc.tree(commit, e.ID, p+"/"); err != nil {
				return err
			}
			continue
		}
		if err := nc.im.nameError(commit, p); err != nil {
			return err
		}
	}
	return nil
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
