package gitbridge

import (
	"context"
	"fmt"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Git import does not compile /<repo>/.hum/policy.yaml into the policy tables
// yet, so core refuses an imported commit that adds or changes it
// (AppendImported) and a snapshot that would carry it (SnapshotToMain). Core
// only sees one commit at a time, though: the commits before the offending
// one would already sit on the frozen legacy/<repo> line. The bridge scans
// the whole range first and refuses the import before writing anything.
//
// The scan looks only at the one path in each tree (root -> .hum ->
// policy.yaml), never diffs whole trees, and memoizes per tree id, so on a
// large history it costs a couple of cat-file reads per commit.

// policyParts is core.HumPolicyFile split into tree entry names.
var policyParts = strings.Split(core.HumPolicyFile, "/")

// policyHit is a commit of the import that touches the policy file.
type policyHit struct {
	commit core.SHA1
	merge  *core.SHA1 // the first-parent merge that brings in a side commit
	verb   string     // "adds", "changes", "deletes", or "has" (snapshot head)
}

// policyScan finds the policy file in git trees.
type policyScan struct {
	cat   *catFile
	memo  map[policyKey]policyEntry
	trees map[core.SHA1]core.SHA1 // commit -> tree
}

type policyKey struct {
	depth int // index into policyParts of the name looked up in id
	id    core.SHA1
}

// policyEntry is what a tree has at the policy path: ok with a non-tree
// entry (file, symlink or gitlink), or nothing.
type policyEntry struct {
	ok bool
	e  TreeEntry
}

func newPolicyScan(cat *catFile) *policyScan {
	return &policyScan{cat: cat, memo: map[policyKey]policyEntry{}, trees: map[core.SHA1]core.SHA1{}}
}

// at returns the policy entry of tree id, walking one tree object per path
// component.
func (s *policyScan) at(id core.SHA1) (policyEntry, error) {
	return s.lookup(0, id)
}

func (s *policyScan) lookup(depth int, id core.SHA1) (policyEntry, error) {
	if id == EmptyTreeSHA {
		return policyEntry{}, nil
	}
	k := policyKey{depth: depth, id: id}
	if pe, ok := s.memo[k]; ok {
		return pe, nil
	}
	data, err := s.cat.read(id, "tree")
	if err != nil {
		return policyEntry{}, err
	}
	es, err := ParseTree(data)
	if err != nil {
		return policyEntry{}, err
	}
	var pe policyEntry
	for _, e := range es {
		if e.Name != policyParts[depth] {
			continue
		}
		// A tree has each name once: this entry decides.
		last := depth == len(policyParts)-1
		if last && e.Mode != ModeTree {
			pe = policyEntry{ok: true, e: e}
		} else if !last && e.Mode == ModeTree {
			if pe, err = s.lookup(depth+1, e.ID); err != nil {
				return policyEntry{}, err
			}
		}
		break
	}
	s.memo[k] = pe
	return pe, nil
}

// tree returns the tree of a commit.
func (s *policyScan) tree(id core.SHA1) (core.SHA1, error) {
	if t, ok := s.trees[id]; ok {
		return t, nil
	}
	raw, err := s.cat.read(id, "commit")
	if err != nil {
		return core.SHA1{}, err
	}
	pc, err := ParseCommit(raw)
	if err != nil {
		return core.SHA1{}, fmt.Errorf("gitbridge: commit %s: %w", Hex(id), err)
	}
	s.trees[id] = pc.Tree
	return pc.Tree, nil
}

// changed compares the policy entry of two trees: "" when the same.
func (s *policyScan) changed(prev, next core.SHA1) (string, error) {
	a, err := s.at(prev)
	if err != nil {
		return "", err
	}
	b, err := s.at(next)
	if err != nil {
		return "", err
	}
	switch {
	case !a.ok && b.ok:
		return "adds", nil
	case a.ok && !b.ok:
		return "deletes", nil
	case a.ok && b.ok && a.e != b.e:
		return "changes", nil
	}
	return "", nil
}

// sideChanged checks a side commit against its first parent (the empty tree
// for a root), the same way `git log -p` shows it. Any policy file that
// reaches the imported tree also shows on the first-parent merge itself.
func (s *policyScan) sideChanged(id core.SHA1) (string, error) {
	raw, err := s.cat.read(id, "commit")
	if err != nil {
		return "", err
	}
	pc, err := ParseCommit(raw)
	if err != nil {
		return "", fmt.Errorf("gitbridge: side commit %s: %w", Hex(id), err)
	}
	s.trees[id] = pc.Tree
	prev := EmptyTreeSHA
	if len(pc.Parents) > 0 {
		if prev, err = s.tree(pc.Parents[0]); err != nil {
			return "", err
		}
	}
	return s.changed(prev, pc.Tree)
}

// scanPolicy walks the commits this import would write, chain[start:] on the
// first-parent line (each against the previous one, as the import diffs
// them) and the side commits of its merges, and returns the first that adds,
// changes or deletes the policy file; then the head tree the snapshot would
// put on main. It only reads git objects and never calls core. sides gets the
// side commits of each merge (by chain index), so the import does not list
// them twice.
func scanPolicy(ctx context.Context, im *importer, chain []core.SHA1, start int, prevTree core.SHA1, sides map[int][]core.SHA1) (*policyHit, error) {
	s := newPolicyScan(im.cat)
	for i := start; i < len(chain); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := chain[i]
		raw, err := im.cat.read(id, "commit")
		if err != nil {
			return nil, err
		}
		pc, err := ParseCommit(raw)
		if err != nil {
			return nil, fmt.Errorf("gitbridge: commit %s: %w", Hex(id), err)
		}
		s.trees[id] = pc.Tree
		if len(pc.Parents) > 1 {
			side, err := im.sideCommits(ctx, pc.Parents)
			if err != nil {
				return nil, err
			}
			sides[i] = side
			for _, sc := range side {
				verb, err := s.sideChanged(sc)
				if err != nil {
					return nil, err
				}
				if verb != "" {
					m := id
					return &policyHit{commit: sc, merge: &m, verb: verb}, nil
				}
			}
		}
		verb, err := s.changed(prevTree, pc.Tree)
		if err != nil {
			return nil, err
		}
		if verb != "" {
			return &policyHit{commit: id, verb: verb}, nil
		}
		prevTree = pc.Tree
	}
	// The snapshot puts the head tree on main (also when a resume has no new
	// commits left).
	head := chain[len(chain)-1]
	t, err := s.tree(head)
	if err != nil {
		return nil, err
	}
	pe, err := s.at(t)
	if err != nil {
		return nil, err
	}
	if pe.ok {
		return &policyHit{commit: head, verb: "has"}, nil
	}
	return nil, nil
}

// policyRefused is the INVALID_ARGUMENT for an import that carries the
// policy file, worded like core's (pgcore importPolicyRefused).
func policyRefused(h *policyHit, prefix string) error {
	what := "commit " + Hex(h.commit)
	switch {
	case h.merge != nil:
		what = "side commit " + Hex(h.commit) + " (merged by " + Hex(*h.merge) + ")"
	case h.verb == "has":
		what = "source head " + Hex(h.commit)
	}
	if h.verb == "adds" || h.verb == "changes" {
		what += " adds or changes "
	} else {
		what += " " + h.verb + " "
	}
	return &core.Error{Code: apierr.InvalidArgument, Message: fmt.Sprintf("%s%s: git imports that carry %s are not supported yet; "+
		"import a history without it and add the policy through a normal draft and merge instead", what, prefix+core.HumPolicyFile, core.HumPolicyFile)}
}
