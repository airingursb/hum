package gitbridge

import (
	"github.com/airingursb/hum/internal/core"
)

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
