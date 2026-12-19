package gitbridge

import (
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// GlobMatcher is a core.RetentionMatcher with segment globs: "*" matches any
// run of characters inside one path segment, "**" as a whole segment matches
// zero or more segments; everything else is literal. Patterns are relative to
// the repo root. Core must use the same semantics for merge rules (6.8); if
// core ships its own matcher, pass that one in Config.Matcher instead.
type GlobMatcher struct{}

var _ core.RetentionMatcher = GlobMatcher{}

// Match returns the first rule (by Ord) whose pattern matches.
func (GlobMatcher) Match(set core.RetentionRuleSet, repoRelPath string) *core.RetentionRule {
	var best *core.RetentionRule
	for i := range set.Rules {
		r := &set.Rules[i]
		if (best == nil || r.Ord < best.Ord) && MatchGlob(r.Pattern, repoRelPath) {
			best = r
		}
	}
	return best
}

// MatchGlob reports whether path matches pattern (see GlobMatcher).
func MatchGlob(pattern, path string) bool {
	return matchSegs(strings.Split(strings.Trim(pattern, "/"), "/"), strings.Split(path, "/"))
}

func matchSegs(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Collapse consecutive "**".
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if matchSegs(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 || !matchSeg(pat[0], segs[0]) {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

// matchSeg matches one segment where '*' is any run of characters.
func matchSeg(p, s string) bool {
	parts := strings.Split(p, "*")
	if len(parts) == 1 {
		return p == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return strings.HasSuffix(s, last)
}

// skipExport reports whether a repo-relative path is left out of the export
// under set (12.11: a matching rule with ExportSkip).
func skipExport(m core.RetentionMatcher, set core.RetentionRuleSet, rel string) bool {
	if len(set.Rules) == 0 {
		return false
	}
	r := m.Match(set, rel)
	return r != nil && r.Export == core.ExportSkip
}

// addedSkipPatterns lists skip patterns in next that were not in prev, in
// rule order: these get a "Hum-Retention: skip <pattern>" trailer (12.11).
func addedSkipPatterns(prev, next core.RetentionRuleSet) []string {
	had := map[string]bool{}
	for _, r := range prev.Rules {
		if r.Export == core.ExportSkip {
			had[r.Pattern] = true
		}
	}
	rules := append([]core.RetentionRule(nil), next.Rules...)
	sortRules(rules)
	var out []string
	for _, r := range rules {
		if r.Export == core.ExportSkip && !had[r.Pattern] {
			out = append(out, r.Pattern)
			had[r.Pattern] = true
		}
	}
	return out
}

func sortRules(rs []core.RetentionRule) {
	for i := 1; i < len(rs); i++ {
		for j := i; j > 0 && rs[j].Ord < rs[j-1].Ord; j-- {
			rs[j], rs[j-1] = rs[j-1], rs[j]
		}
	}
}

// sameSkipSet reports whether two rule sets skip the same patterns in the same
// order, i.e. the exported tree does not change because of retention.
func sameSkipSet(a, b core.RetentionRuleSet) bool {
	pa, pb := skipPatterns(a), skipPatterns(b)
	if len(pa) != len(pb) {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return false
		}
	}
	return true
}

func skipPatterns(s core.RetentionRuleSet) []string {
	rules := append([]core.RetentionRule(nil), s.Rules...)
	sortRules(rules)
	var out []string
	for _, r := range rules {
		out = append(out, r.Pattern+"\x00"+string(rune('0'+r.Export)))
	}
	return out
}
