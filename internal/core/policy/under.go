package policy

import (
	"slices"
	"sort"
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// LevelsUnder returns every level a path at or below dir can have under
// snap, ascending and without repeats: LevelOf(dir) and the level of every
// rule prefix and policy file below it. pgcore uses it for the level in an
// upload's staging key, which must be at least the level of any path the
// draft's scope can reach (4.3, D43). A dir without trailing "/" is read as
// that path and as the directory below it.
//
// ok is false when snap was not compiled by this package: its rules cannot
// be listed, so the caller must assume the highest configured level.
func LevelsUnder(snap core.PolicySnapshot, dir string) (levels []core.Level, ok bool) {
	s, ours := snap.(*snapshot)
	if !ours {
		return nil, false
	}
	add := func(l core.Level) {
		if !slices.Contains(levels, l) {
			levels = append(levels, l)
		}
	}
	add(s.LevelOf(dir))
	sub := dir
	if !strings.HasSuffix(sub, "/") {
		sub += "/"
		add(s.LevelOf(sub))
	}
	ps := s.prefixes
	for i := sort.SearchStrings(ps, sub); i < len(ps) && strings.HasPrefix(ps[i], sub); i++ {
		add(s.nodes[ps[i]].level)
	}
	// A policy file's level can come from a rule outside dir (LevelOf), so
	// it is not always among the prefixes above.
	for repo := range s.repos {
		for _, f := range []string{"/" + repo + policyFileSuffix, "/" + repo + mergeFileSuffix} {
			if strings.HasPrefix(f, sub) || f == dir {
				add(s.LevelOf(f))
			}
		}
	}
	slices.Sort(levels)
	return levels, true
}

// CanReadSubtree reports whether c can read every path at and below dir.
// A decision can only change where a rule starts (its prefix), at a repo's
// root (its default level) or at a repo's policy files (whose level comes
// from LevelOf, D43 Q2). So CanRead on dir itself and on each of those
// points below it answers for the whole subtree, exactly: the level, the
// agent condition and the key's paths (a prefix check, so dir covers what
// is below it).
//
// A path without a trailing "/" is a file: CanRead on it. A snapshot that
// is not this package's cannot list its rules: false (#218).
func CanReadSubtree(c core.Caller, snap core.PolicySnapshot, lc core.LevelConfig, dir string) bool {
	if !CanRead(c, snap, lc, dir).OK {
		return false
	}
	if !strings.HasSuffix(dir, "/") {
		return true
	}
	s, ours := snap.(*snapshot)
	if !ours {
		return false
	}
	for i := sort.SearchStrings(s.prefixes, dir); i < len(s.prefixes) && strings.HasPrefix(s.prefixes[i], dir); i++ {
		if !CanRead(c, snap, lc, s.prefixes[i]).OK {
			return false
		}
	}
	for repo := range s.repos {
		for _, p := range []string{"/" + repo + "/", "/" + repo + policyFileSuffix, "/" + repo + mergeFileSuffix} {
			if strings.HasPrefix(p, dir) && !CanRead(c, snap, lc, p).OK {
				return false
			}
		}
	}
	return true
}
