package gitbridge

import (
	"fmt"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// G6 / T17: the retention matchers side by side. The "gitbridge" column is
// the matcher the exporter actually uses by default (Config.withDefaults),
// which since #131 is merge.RetentionMatcher, so the two columns must always
// agree; pgcore uses merge.RetentionMatcher too since R3 (#161), so there is
// no third matcher left to compare. A case's want is the semantics #131
// settled (lowest Ord wins; a trailing "**" matches one or more segments)
// and is asserted on both columns.

// matcherCaseCount guards against cases being dropped silently.
const matcherCaseCount = 84

var compareMatchers = []struct {
	name string
	m    core.RetentionMatcher
}{
	{"gitbridge", (&Config{}).withDefaults().Matcher},
	{"merge", merge.RetentionMatcher{}},
}

// matchLabel names the rule a matcher picked: "pattern#ord", or "-".
func matchLabel(m core.RetentionMatcher, set core.RetentionRuleSet, path string) string {
	r := m.Match(set, path)
	if r == nil {
		return "-"
	}
	return fmt.Sprintf("%s#%d", r.Pattern, r.Ord)
}

type compareRow struct {
	group, rules, path string
	got                [2]string
}

func runCompare(t *testing.T, group string, set core.RetentionRuleSet, path, want string) compareRow {
	t.Helper()
	var parts []string
	for _, r := range set.Rules {
		parts = append(parts, fmt.Sprintf("%s#%d", r.Pattern, r.Ord))
	}
	row := compareRow{group: group, rules: strings.Join(parts, ", "), path: path}
	for i, cm := range compareMatchers {
		row.got[i] = matchLabel(cm.m, set, path)
	}
	if row.got[0] != row.got[1] {
		t.Errorf("%s: rules [%s] path %q: gitbridge default says %s, merge says %s; #131 makes them the same matcher", group, row.rules, path, row.got[0], row.got[1])
	}
	for i := range row.got {
		if want != "" && row.got[i] != want {
			t.Errorf("%s: rules [%s] path %q: %s says %s, want %s (#131)", group, row.rules, path, compareMatchers[i].name, row.got[i], want)
		}
	}
	return row
}

func oneRule(pattern string) core.RetentionRuleSet {
	return core.RetentionRuleSet{Repo: "kb", Rules: []core.RetentionRule{{Ord: 1, Pattern: pattern, KeepVersions: 1, Export: core.ExportSkip}}}
}

func rulesOf(pairs ...any) core.RetentionRuleSet {
	set := core.RetentionRuleSet{Repo: "kb"}
	for i := 0; i < len(pairs); i += 2 {
		set.Rules = append(set.Rules, core.RetentionRule{Pattern: pairs[i].(string), Ord: pairs[i+1].(int), KeepVersions: 1, Export: core.ExportSkip})
	}
	return set
}

func TestMatcherCompare(t *testing.T) {
	// want: "y" (matches), "n" (no match), "" (no expectation, just compare).
	single := []struct {
		group, pattern, path, want string
	}{
		{"star", "*", "a.md", "y"},
		{"star", "*", "docs/a.md", "n"},
		{"star", "*.md", "a.md", "y"},
		{"star", "*.md", "docs/a.md", "n"},
		{"star", "*.md", ".md", "y"},
		{"star", "a*b", "ab", "y"},
		{"star", "a*b", "axxb", "y"},
		{"star", "a*b*c", "abxbc", "y"},
		{"star", "docs/*", "docs/a.md", "y"},
		{"star", "docs/*", "docs/x/a.md", "n"},
		{"star", "docs/*", "docs", "n"},

		{"globstar", "**", "a", "y"},
		{"globstar", "**", "a/b/c", "y"},
		{"globstar", "**/*.md", "a.md", "y"},
		{"globstar", "**/*.md", "x/y/a.md", "y"},
		{"globstar", "**/x", "x", "y"},
		{"globstar", "**/x", "a/b/x", "y"},
		{"globstar", "docs/**", "docs/a", "y"},
		{"globstar", "docs/**", "docs/a/b", "y"},
		{"globstar", "docs/**", "docs", "n"}, // #131: trailing ** needs a segment
		{"globstar", "docs/**", "docsx/a", "n"},
		{"globstar", "a/**/b", "a/b", "y"},
		{"globstar", "a/**/b", "a/x/b", "y"},
		{"globstar", "a/**/b", "a/x/y/b", "y"},
		{"globstar", "a/**/b", "a/x/y/c", "n"},
		{"globstar", "**/**/x", "x", "y"},
		{"globstar", "a/**/**", "a/b", "y"},
		{"globstar", "a/**/**", "a", "n"}, // #131: trailing ** needs a segment
		{"globstar", "a**", "abc", ""},
		{"globstar", "**b", "ab", ""},
		{"globstar", "a/**b/c", "a/xb/c", ""},

		{"question", "?.md", "a.md", ""},
		{"question", "?.md", "?.md", ""},
		{"question", "?.md", "ab.md", "n"},
		{"question", "docs/?", "docs/a", ""},

		{"class", "[ab].md", "a.md", ""},
		{"class", "[ab].md", "[ab].md", ""},
		{"class", "[ab].md", "c.md", "n"},
		{"class", "[a-c]*", "b.txt", ""},
		{"class", "[!a].md", "b.md", ""},
		{"class", "[^a].md", "b.md", ""},
		{"class", "[", "[", ""},
		{"class", "a[", "a[", ""},

		{"trailing-slash", "docs/", "docs", ""},
		{"trailing-slash", "docs/", "docs/a", ""},
		{"trailing-slash", "docs/**/", "docs/a", ""},
		{"leading-slash", "/docs/**", "docs/a", ""},
		{"leading-slash", "/a.md", "a.md", ""},
		{"leading-slash", "a.md", "/a.md", ""},
		{"path-shape", "docs/**", "docs/a/", ""},
		{"path-shape", "**", "", ""},
		{"path-shape", "a/*/b", "a//b", ""},
		{"empty-seg", "a//b", "a/b", ""},
		{"empty-seg", "a//b", "a//b", ""},
		{"dot-seg", "./a.md", "a.md", ""},
		{"dot-seg", "a/../b", "b", ""},
		{"empty", "", "", ""},
		{"empty", "", "a", "n"},

		{"escape", `\*.md`, "*.md", ""},
		{"escape", `\*.md`, "a.md", ""},
		{"escape", `a\?`, "a?", ""},
		{"escape", `a\b`, `a\b`, ""},
		{"escape", `a\b`, "ab", ""},

		{"case", "Docs/**", "docs/a", "n"},
		{"case", "*.MD", "a.md", "n"},
		{"case", "readme.md", "README.md", "n"},

		{"dotfile", "*", ".env", ""},
		{"dotfile", ".*", ".env", "y"},
		{"dotfile", "**", ".git/config", ""},
		{"dotfile", "**/.git/**", ".git/config", "y"},
		{"dotfile", "**/*", "a/.hidden", ""},
		{"dotfile", ".hum/*", ".hum/merge.yaml", "y"},
	}
	var rows []compareRow
	for _, c := range single {
		want := ""
		switch c.want {
		case "y":
			want = c.pattern + "#1"
		case "n":
			want = "-"
		}
		rows = append(rows, runCompare(t, c.group, oneRule(c.pattern), c.path, want))
	}

	// Rule order: Ord vs slice position, overlapping rules. #131: the
	// matching rule with the lowest Ord wins, whatever its slice position.
	ordered := []struct {
		group string
		set   core.RetentionRuleSet
		path  string
		want  string
	}{
		{"order-sorted", rulesOf("docs/a.md", 1, "docs/**", 2), "docs/a.md", "docs/a.md#1"},
		{"order-sorted", rulesOf("docs/**", 1, "docs/a.md", 2), "docs/a.md", "docs/**#1"},
		{"order-shuffled", rulesOf("docs/**", 2, "docs/a.md", 1), "docs/a.md", "docs/a.md#1"},
		{"order-shuffled", rulesOf("docs/a.md", 2, "docs/**", 1), "docs/a.md", "docs/**#1"},
		{"order-shuffled", rulesOf("docs/**", 2, "docs/a.md", 1), "docs/b.md", "docs/**#2"},
		{"order-shuffled", rulesOf("**", 3, "*.md", 2, "a.md", 1), "a.md", "a.md#1"},
		{"order-shuffled", rulesOf("**", 3, "*.md", 2, "a.md", 1), "b.md", "*.md#2"},
		{"order-shuffled", rulesOf("**", 3, "*.md", 2, "a.md", 1), "x/b.txt", "**#3"},
		{"order-shuffled", rulesOf("x/**", 5, "nomatch/**", 1, "**/*.log", 3), "x/a.log", "**/*.log#3"},
		{"order-gaps", rulesOf("**/*.log", 10, "logs/**", 7), "logs/a.log", "logs/**#7"},
		{"order-dup-pattern", rulesOf("state/**", 2, "state/**", 1), "state/s.json", "state/**#1"},
		{"order-none", rulesOf("a/**", 2, "b/**", 1), "c/x", "-"},
	}
	for _, c := range ordered {
		rows = append(rows, runCompare(t, c.group, c.set, c.path, c.want))
	}

	if len(rows) != matcherCaseCount {
		t.Errorf("ran %d cases, want %d: a case was added or dropped; update matcherCaseCount if that was intended", len(rows), matcherCaseCount)
	}
	if testing.Verbose() || t.Failed() {
		var b strings.Builder
		b.WriteString("\n| 组 | 规则(pattern#ord, 切片顺序) | 路径 | gitbridge | merge |\n|---|---|---|---|---|\n")
		for _, r := range rows {
			fmt.Fprintf(&b, "| %s | `%s` | `%s` | %s | %s |\n", r.group, r.rules, r.path, r.got[0], r.got[1])
		}
		t.Logf("all %d cases:%s", len(rows), b.String())
	}
}
