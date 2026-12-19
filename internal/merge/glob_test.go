package merge

import (
	"testing"

	"github.com/airingursb/hum/internal/core"
)

func TestMatchPath(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"CHANGELOG.md", "CHANGELOG.md", true},
		{"CHANGELOG.md", "docs/CHANGELOG.md", false}, // anchored at the repo root
		{"CHANGELOG.md", "changelog.md", false},      // case-sensitive
		{"docs/decisions/log.md", "docs/decisions/log.md", true},
		{"*.md", "a.md", true},
		{"*.md", "docs/a.md", false}, // * stays inside a segment
		{"*", "a", true},
		{"*", "a/b", false},
		{"**", "a", true},
		{"**", "a/b/c", true},
		{"**/*", "top.txt", true},
		{"**/*", "a/b/c.txt", true},
		{"**/*.png", "logo.png", true},
		{"**/*.png", "img/x/logo.png", true},
		{"**/*.png", "img/logo.png.txt", false},
		{"**/timeline.md", "topics/a/timeline.md", true},
		{"**/timeline.md", "timeline.md", true},
		{"**/timeline.md", "topics/a/timeline.md.bak", false},
		{"topics/*/timeline.md", "topics/a/timeline.md", true},
		{"topics/*/timeline.md", "topics/a/b/timeline.md", false},
		{"topics/*/timeline.md", "topics//timeline.md", false},
		{"topics/*/state/**", "topics/a/state/x.json", true},
		{"topics/*/state/**", "topics/a/state/deep/x.json", true},
		{"topics/*/state/**", "topics/a/state", false}, // trailing ** needs a segment
		{"migrations/**", "migrations/0001_init.sql", true},
		{"migrations/**", "migrations", false},
		{"migrations/**", "other/migrations/x.sql", false},
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/b", true},
		{"a/**/b", "a/x/y/b", true},
		{"a/**/b", "a/x/y/c", false},
		{"a/**/**/b", "a/b", true},
		{"**/x/**", "x/y", true},
		{"**/x/**", "p/q/x/y/z", true},
		{"**/x/**", "p/x", false},
		{"*_test.go", "merge_test.go", true},
		{"*_test.go", "_test.go", true},
		{"a*b*c", "abc", true},
		{"a*b*c", "aXXbYYc", true},
		{"a*b*c", "aXXbYY", false},
		{"*.*", "noext", false},
		{"file?.txt", "file?.txt", true}, // ? is literal
		{"file?.txt", "file1.txt", false},
		{"[ab].txt", "[ab].txt", true}, // [ is literal
		{"[ab].txt", "a.txt", false},
		{"文档/*.md", "文档/说明.md", true},
		{"docs/*.md", "docs/说明.md", true},
		{"go.sum", "go.sum", true},
		{"go.sum", "vendor/go.sum", false},
		{"", "a", false},
		{"/a", "a", false},
		{"a/", "a/b", false},
		{"a**", "a", false},
		{"**", "", false},
		{"**", "/a", false},
		{"**", "a/", false},
	}
	for _, c := range cases {
		if got := MatchPath(c.pattern, c.path); got != c.want {
			t.Errorf("MatchPath(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}

func TestCheckPattern(t *testing.T) {
	good := []string{"a", "a/b", "*", "**", "**/*", "a/**/b", "x/**", "*.md", "a b/c d", "文档/**"}
	bad := []string{"", "/a", "a/", "a//b", "./a", "a/../b", "a/.", `a\b`, "a**", "**b", "a/***/b", "a\x00b", "a\nb"}
	for _, p := range good {
		if r := checkPattern(p); r != "" {
			t.Errorf("checkPattern(%q) = %q, want ok", p, r)
		}
	}
	for _, p := range bad {
		if checkPattern(p) == "" {
			t.Errorf("checkPattern(%q) accepted a bad pattern", p)
		}
	}
}

func TestRuleForFirstMatchWins(t *testing.T) {
	rules := []core.MergeRule{
		{Pattern: "CHANGELOG.md", Strategy: core.StrategyAppend, AllowAutoMerge: true},
		{Pattern: "**/*.png", Strategy: core.StrategyNone, AllowAutoMerge: true},
		{Pattern: "**/*", Strategy: core.StrategyText, AllowAutoMerge: true},
		{Pattern: "never/**", Strategy: core.StrategyNone, AllowAutoMerge: true},
	}
	for path, want := range map[string]core.Strategy{
		"CHANGELOG.md":      core.StrategyAppend,
		"docs/CHANGELOG.md": core.StrategyText,
		"a/b.png":           core.StrategyNone,
		"never/x":           core.StrategyText, // shadowed by **/*
	} {
		if got := StrategyFor(rules, path); got != want {
			t.Errorf("StrategyFor(%q) = %d, want %d", path, got, want)
		}
	}
	if got := StrategyFor(nil, "x"); got != core.StrategyText {
		t.Errorf("no rules: got %d, want text", got)
	}
	if RuleFor(rules[:2], "x.go") != nil {
		t.Error("RuleFor matched nothing but returned a rule")
	}
}

func TestRelPath(t *testing.T) {
	cases := []struct {
		repo, path, rel string
		ok              bool
	}{
		{"/kb/", "/kb/docs/a.md", "docs/a.md", true},
		{"/kb", "/kb/docs/a.md", "docs/a.md", true},
		{"/kb/", "/kb/", "", false},
		{"/kb/", "/kbx/a", "", false},
		{"/kb/", "/other/a", "", false},
		{"/", "/a/b", "a/b", true},
	}
	for _, c := range cases {
		rel, ok := RelPath(c.repo, c.path)
		if rel != c.rel || ok != c.ok {
			t.Errorf("RelPath(%q, %q) = %q, %v; want %q, %v", c.repo, c.path, rel, ok, c.rel, c.ok)
		}
	}
}

func TestRetentionMatcher(t *testing.T) {
	set := core.RetentionRuleSet{Repo: "/kb/", Rules: []core.RetentionRule{
		{Ord: 2, Pattern: "topics/**", KeepDays: 30},
		{Ord: 1, Pattern: "topics/*/state/**", KeepVersions: 20, KeepDays: 7},
		{Ord: 3, Pattern: "topics/*/owners.json", KeepVersions: 5},
	}}
	m := RetentionMatcher{}
	if r := m.Match(set, "topics/a/state/x.json"); r == nil || r.Ord != 1 {
		t.Errorf("state file: got %+v, want ord 1", r)
	}
	if r := m.Match(set, "topics/a/owners.json"); r == nil || r.Ord != 2 {
		t.Errorf("owners.json: got %+v, want ord 2 (first by ord)", r)
	}
	if r := m.Match(set, "readme.md"); r != nil {
		t.Errorf("unmatched path: got %+v, want nil (keep all)", r)
	}
	if r := m.Match(core.RetentionRuleSet{}, "x"); r != nil {
		t.Errorf("empty set: got %+v", r)
	}
}

func FuzzMatchPath(f *testing.F) {
	f.Add("**/*.md", "a/b/c.md")
	f.Add("a/**/b/**", "a/x/b/y")
	f.Add("*a*a*a*", "aaaaaaaaaaaaaaaaaaaab")
	f.Fuzz(func(t *testing.T, pattern, path string) {
		got := MatchPath(pattern, path)
		if got && checkPattern(pattern) != "" {
			t.Fatalf("invalid pattern %q matched", pattern)
		}
		// A pattern with no wildcard matches only itself.
		if checkPattern(pattern) == "" && validRelPath(path) && !containsStar(pattern) && got != (pattern == path) {
			t.Fatalf("literal %q vs %q: %v", pattern, path, got)
		}
		// "**" matches every non-empty path.
		if validRelPath(path) && !MatchPath("**", path) {
			t.Fatalf(`"**" did not match %q`, path)
		}
	})
}

func containsStar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '*' {
			return true
		}
	}
	return false
}
