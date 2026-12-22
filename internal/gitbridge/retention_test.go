package gitbridge

import (
	"testing"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// TestGlob runs the export skip patterns through the matcher gitbridge uses
// by default (merge.RetentionMatcher since #131), so the export follows the
// .hum/merge.yaml pattern semantics of 6.8.
func TestGlob(t *testing.T) {
	m := (&Config{}).withDefaults().Matcher
	if _, ok := m.(merge.RetentionMatcher); !ok {
		t.Fatalf("default matcher is %T, want merge.RetentionMatcher (#131)", m)
	}
	for _, tc := range []struct {
		pat, path string
		ok        bool
	}{
		{"topics/*/state/**", "topics/a/state/x.json", true},
		{"topics/*/state/**", "topics/a/state/x/y.json", true},
		{"topics/*/state/**", "topics/a/b/state/x.json", false},
		{"topics/*/owners.json", "topics/a/owners.json", true},
		{"**/timeline.md", "timeline.md", true},
		{"**/timeline.md", "a/b/timeline.md", true},
		{"**/*", "anything/at/all", true},
		{"*.md", "a/b.md", false},
		{"a*b*c", "aXXbYYc", true},
		{"a*b*c", "aXXbYY", false},
		{"docs/a.md", "docs/a.md", true},
		// #131: a trailing ** needs at least one segment.
		{"docs/**", "docs", false},
		{"docs/**", "docs/a", true},
	} {
		r := m.Match(core.RetentionRuleSet{Rules: []core.RetentionRule{{Ord: 1, Pattern: tc.pat}}}, tc.path)
		if got := r != nil; got != tc.ok {
			t.Errorf("%s ~ %s: %v", tc.pat, tc.path, got)
		}
	}
	set := core.RetentionRuleSet{Rules: []core.RetentionRule{
		{Ord: 2, Pattern: "**/*.json", Export: core.ExportSkip},
		{Ord: 1, Pattern: "state/**", Export: core.ExportSkip},
	}}
	if r := m.Match(set, "state/a.json"); r == nil || r.Ord != 1 {
		t.Fatalf("first match by Ord: %+v", r)
	}
	if got := addedSkipPatterns(core.RetentionRuleSet{Rules: set.Rules[:1]}, set); len(got) != 1 || got[0] != "state/**" {
		t.Fatalf("added patterns %v", got)
	}
}
