package merge

import (
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// Path patterns of .hum/merge.yaml (rules: and retention:, 6.8, 6.13).
//
// A pattern is relative to the repo root and anchored there; segments are
// separated by "/". Within a segment "*" matches any run of characters other
// than "/", including none. A segment that is exactly "**" matches any number
// of whole segments: none or more when it is leading or in the middle
// ("**/x.md" matches "x.md" and "a/b/x.md"; "a/**/b" matches "a/b"), one or
// more when it is the last segment ("docs/**" matches everything under docs/,
// not a file named "docs"). Every other character, "?" and "[" included,
// matches itself. Matching is case-sensitive and works on bytes.
//
// Rejected patterns (reason bad_pattern): empty, a leading or trailing "/",
// an empty segment ("a//b"), "." or ".." segments, a backslash, a control
// character, and "**" inside a segment ("a**", "**b").

// checkPattern returns "" for a valid pattern, or why it is not.
func checkPattern(p string) string {
	switch {
	case p == "":
		return "empty pattern"
	case strings.HasPrefix(p, "/"):
		return "pattern must be relative to the repo root (no leading /)"
	case strings.HasSuffix(p, "/"):
		return "pattern must not end with /; use dir/** for a directory"
	case strings.Contains(p, `\`):
		return `pattern must not contain \`
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return "pattern must not contain control characters"
		}
	}
	for _, seg := range strings.Split(p, "/") {
		switch {
		case seg == "":
			return "pattern must not contain an empty segment (//)"
		case seg == "." || seg == "..":
			return "pattern must not contain . or .. segments"
		case seg != "**" && strings.Contains(seg, "**"):
			return "** must be a whole path segment"
		}
	}
	return ""
}

// MatchPath reports whether the repo-relative path (no leading "/") matches
// pattern. An invalid pattern, and a path with an empty segment, match
// nothing.
func MatchPath(pattern, relPath string) bool {
	if checkPattern(pattern) != "" || !validRelPath(relPath) {
		return false
	}
	return matchSegments(strings.Split(pattern, "/"), strings.Split(relPath, "/"))
}

func validRelPath(p string) bool {
	return p != "" && !strings.HasPrefix(p, "/") && !strings.HasSuffix(p, "/") && !strings.Contains(p, "//")
}

func matchSegments(pat, segs []string) bool {
	// memo[i][j]: pat[i:] against segs[j:] already known not to match.
	memo := make(map[[2]int]bool)
	var rec func(i, j int) bool
	rec = func(i, j int) bool {
		key := [2]int{i, j}
		if v, ok := memo[key]; ok {
			return v
		}
		var res bool
		switch {
		case i == len(pat):
			res = j == len(segs)
		case pat[i] == "**":
			min := 0
			if i == len(pat)-1 {
				min = 1 // trailing ** needs at least one segment
			}
			for k := j + min; k <= len(segs); k++ {
				if rec(i+1, k) {
					res = true
					break
				}
			}
		case j < len(segs) && matchSegment(pat[i], segs[j]):
			res = rec(i+1, j+1)
		}
		memo[key] = res
		return res
	}
	return rec(0, 0)
}

// matchSegment matches one segment against a pattern segment where "*"
// matches any run of bytes. Greedy with backtracking to the last star.
func matchSegment(p, s string) bool {
	pi, si := 0, 0
	star, mark := -1, 0
	for si < len(s) {
		switch {
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, si
			pi++
		case pi < len(p) && p[pi] == s[si]:
			pi++
			si++
		case star >= 0:
			pi = star + 1
			mark++
			si = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// RelPath turns an absolute hum path into a path relative to repo, the form
// patterns match against. repo is "/kb/" or "/kb"; path is "/kb/docs/a.md".
// ok is false when path is not inside repo.
func RelPath(repo, path string) (rel string, ok bool) {
	if !strings.HasSuffix(repo, "/") {
		repo += "/"
	}
	if !strings.HasPrefix(path, repo) || len(path) == len(repo) {
		return "", false
	}
	return path[len(repo):], true
}

// RuleFor returns the first rule whose pattern matches the repo-relative
// path, or nil (7.5: top to bottom, first match wins).
func RuleFor(rules []core.MergeRule, relPath string) *core.MergeRule {
	for i := range rules {
		if MatchPath(rules[i].Pattern, relPath) {
			return &rules[i]
		}
	}
	return nil
}

// StrategyFor returns the strategy for a repo-relative path: the first
// matching rule's, or text when none matches (7.5). Binary content under text
// still conflicts, which is the "binary default none" of 6.8.
func StrategyFor(rules []core.MergeRule, relPath string) core.Strategy {
	if r := RuleFor(rules, relPath); r != nil {
		return r.Strategy
	}
	return core.StrategyText
}

// RetentionMatcher implements core.RetentionMatcher with the same patterns as
// the merge rules.
type RetentionMatcher struct{}

var _ core.RetentionMatcher = RetentionMatcher{}

// Match returns the matching rule with the lowest Ord, or nil.
func (RetentionMatcher) Match(set core.RetentionRuleSet, relPath string) *core.RetentionRule {
	var best *core.RetentionRule
	for i := range set.Rules {
		r := &set.Rules[i]
		if (best == nil || r.Ord < best.Ord) && MatchPath(r.Pattern, relPath) {
			best = r
		}
	}
	return best
}
