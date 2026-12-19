package pgcore

import (
	"fmt"
	"math"
	"path"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// ConfigParser parses /<repo>/.hum/merge.yaml (7.5 rules:, 6.13 retention:).
// It implements core.HumConfigParser.
type ConfigParser struct{}

var _ core.HumConfigParser = ConfigParser{}

var strategyNames = map[string]core.Strategy{
	"text":       core.StrategyText,
	"append":     core.StrategyAppend,
	"regenerate": core.StrategyRegenerate,
	"json":       core.StrategyJSON,
	"ast":        core.StrategyAST,
	"none":       core.StrategyNone,
}

// Parse validates and compiles the file. repo is the repo prefix ("/kb/").
func (ConfigParser) Parse(repo string, data []byte) (core.HumConfig, error) {
	file := repo + core.HumConfigFile
	bad := func(line int, field, reason string) error {
		return withDetails(cerrf(apierr.InvalidArgument, "%s line %d: %s: %s", file, line, field, reason),
			&core.ConfigInvalidDetails{File: file, Line: line, Field: field, Reason: reason})
	}
	var cfg core.HumConfig
	if len(strings.TrimSpace(string(data))) == 0 {
		return cfg, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		line := 0
		if te, ok := err.(*yaml.TypeError); ok && len(te.Errors) > 0 {
			_, _ = fmt.Sscanf(te.Errors[0], "line %d", &line)
		} else {
			_, _ = fmt.Sscanf(strings.TrimPrefix(err.Error(), "yaml: "), "line %d", &line)
		}
		return cfg, bad(line, "", "bad_yaml")
	}
	if len(doc.Content) == 0 {
		return cfg, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return cfg, bad(root.Line, "", "not_a_mapping")
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		switch k.Value {
		case "rules":
			rules, err := parseRules(v, bad)
			if err != nil {
				return cfg, err
			}
			cfg.MergeRules = rules
		case "retention":
			rr, err := parseRetention(v, bad)
			if err != nil {
				return cfg, err
			}
			cfg.Retention = rr
		default:
			return cfg, bad(k.Line, k.Value, "unknown_field")
		}
	}
	return cfg, nil
}

type badFn func(line int, field, reason string) error

func seqOf(n *yaml.Node, field string, bad badFn) ([]*yaml.Node, error) {
	if n.Kind == yaml.ScalarNode && (n.Tag == "!!null" || n.Value == "") {
		return nil, nil
	}
	if n.Kind != yaml.SequenceNode {
		return nil, bad(n.Line, field, "not_a_list")
	}
	return n.Content, nil
}

func patternsOf(n *yaml.Node, field string, bad badFn) ([]string, error) {
	var items []*yaml.Node
	switch n.Kind {
	case yaml.ScalarNode:
		items = []*yaml.Node{n}
	case yaml.SequenceNode:
		items = n.Content
	default:
		return nil, bad(n.Line, field, "not_a_list")
	}
	if len(items) == 0 {
		return nil, bad(n.Line, field, "empty")
	}
	var out []string
	for _, it := range items {
		if it.Kind != yaml.ScalarNode || it.Value == "" {
			return nil, bad(it.Line, field, "bad_pattern")
		}
		p := strings.TrimPrefix(it.Value, "/")
		if strings.Contains(p, "\\") || strings.Contains(p, "\x00") || p == "" {
			return nil, bad(it.Line, field, "bad_pattern")
		}
		for _, seg := range strings.Split(p, "/") {
			if seg == ".." || seg == "." || seg == "" {
				return nil, bad(it.Line, field, "bad_pattern")
			}
			if seg != "**" {
				if _, err := path.Match(seg, ""); err != nil {
					return nil, bad(it.Line, field, "bad_pattern")
				}
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func parseRules(n *yaml.Node, bad badFn) ([]core.MergeRule, error) {
	items, err := seqOf(n, "rules", bad)
	if err != nil {
		return nil, err
	}
	var out []core.MergeRule
	for i, it := range items {
		pre := fmt.Sprintf("rules[%d]", i)
		if it.Kind != yaml.MappingNode {
			return nil, bad(it.Line, pre, "not_a_mapping")
		}
		var pats []string
		strategy := core.StrategyText
		allow := true
		for j := 0; j+1 < len(it.Content); j += 2 {
			k, v := it.Content[j], it.Content[j+1]
			f := pre + "." + k.Value
			switch k.Value {
			case "paths":
				if pats, err = patternsOf(v, f, bad); err != nil {
					return nil, err
				}
			case "strategy":
				s, ok := strategyNames[v.Value]
				if !ok || v.Kind != yaml.ScalarNode {
					return nil, bad(v.Line, f, "unknown_strategy")
				}
				strategy = s
			case "allow_auto_merge":
				if v.Value != "true" && v.Value != "false" {
					return nil, bad(v.Line, f, "not_a_bool")
				}
				allow = v.Value == "true"
			case "command", "array_keys":
				// Accepted for the reserved strategies (regenerate, json).
			default:
				return nil, bad(k.Line, f, "unknown_field")
			}
		}
		if len(pats) == 0 {
			return nil, bad(it.Line, pre+".paths", "missing_paths")
		}
		for _, p := range pats {
			out = append(out, core.MergeRule{Pattern: p, Strategy: strategy, AllowAutoMerge: allow})
		}
	}
	return out, nil
}

func parseRetention(n *yaml.Node, bad badFn) ([]core.RetentionRule, error) {
	items, err := seqOf(n, "retention", bad)
	if err != nil {
		return nil, err
	}
	var out []core.RetentionRule
	for i, it := range items {
		pre := fmt.Sprintf("retention[%d]", i)
		if it.Kind != yaml.MappingNode {
			return nil, bad(it.Line, pre, "not_a_mapping")
		}
		var pats []string
		var kv, kd int
		for j := 0; j+1 < len(it.Content); j += 2 {
			k, v := it.Content[j], it.Content[j+1]
			f := pre + "." + k.Value
			switch k.Value {
			case "paths":
				if pats, err = patternsOf(v, f, bad); err != nil {
					return nil, err
				}
			case "keep_versions", "keep_days":
				var x int
				if v.Kind != yaml.ScalarNode || v.Decode(&x) != nil {
					return nil, bad(v.Line, f, "not_an_integer")
				}
				if x < 1 {
					return nil, bad(v.Line, f, "below_minimum")
				}
				// Same limits and reason as merge.keepValue: the column is
				// int, and keep_days stops at merge.MaxKeepDays.
				if x > math.MaxInt32 || (k.Value == "keep_days" && x > merge.MaxKeepDays) {
					return nil, bad(v.Line, f, "bad_value")
				}
				if k.Value == "keep_versions" {
					kv = x
				} else {
					kd = x
				}
			case "export":
				if v.Value != "skip" {
					return nil, bad(v.Line, f, "unknown_export")
				}
			default:
				return nil, bad(k.Line, f, "unknown_field")
			}
		}
		if len(pats) == 0 {
			return nil, bad(it.Line, pre+".paths", "missing_paths")
		}
		if kv == 0 && kd == 0 {
			return nil, bad(it.Line, pre, "missing_keep")
		}
		for _, p := range pats {
			out = append(out, core.RetentionRule{Ord: len(out) + 1, Pattern: p, KeepVersions: kv, KeepDays: kd,
				Export: core.ExportSkip, Line: it.Line})
		}
	}
	return out, nil
}

// globMatch matches a repo-relative path against a pattern with * (one
// segment, no "/") and ** (any number of segments, including none).
func globMatch(pattern, rel string) bool {
	return matchSegs(strings.Split(pattern, "/"), strings.Split(rel, "/"))
}

func matchSegs(p, s []string) bool {
	// Each (pattern index, path index) pair is tried once, so a pattern
	// full of ** stays linear in its length times the path depth; plain
	// backtracking was exponential in the number of **.
	seen := make(map[[2]int]bool)
	var match func(i, j int) bool
	match = func(i, j int) bool {
		k := [2]int{i, j}
		if v, ok := seen[k]; ok {
			return v
		}
		var ok bool
		switch {
		case i == len(p):
			ok = j == len(s)
		case p[i] == "**":
			ok = match(i+1, j) || (j < len(s) && match(i, j+1))
		case j == len(s):
			ok = false
		default:
			m, _ := path.Match(p[i], s[j])
			ok = m && match(i+1, j+1)
		}
		seen[k] = ok
		return ok
	}
	return match(0, 0)
}

// RetentionMatcher implements core.RetentionMatcher with globMatch.
type RetentionMatcher struct{}

func (RetentionMatcher) Match(set core.RetentionRuleSet, rel string) *core.RetentionRule {
	for i := range set.Rules {
		if globMatch(set.Rules[i].Pattern, rel) {
			r := set.Rules[i]
			return &r
		}
	}
	return nil
}

// strategyFor returns the first matching merge rule's strategy; unmatched
// paths use text (binary content conflicts inside the merger, 7.5).
func strategyFor(rules []core.MergeRule, rel string) core.Strategy {
	for _, r := range rules {
		if globMatch(r.Pattern, rel) {
			return r.Strategy
		}
	}
	return core.StrategyText
}
