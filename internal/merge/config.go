package merge

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// The config file is <repo>/.hum/merge.yaml (core.HumConfigFile) with two
// optional top-level sections, each a list read top to bottom where the
// first matching entry wins (7.5, 6.13):
//
//	rules:
//	  - paths: ["CHANGELOG.md", "docs/decisions/log.md"]
//	    strategy: append          # text | append | none | regenerate | json | ast
//	  - paths: ["go.sum"]
//	    strategy: regenerate
//	    command: "go mod tidy"    # regenerate only
//	  - paths: ["topics/*/owners.json"]
//	    strategy: json
//	    array_keys: { scopes: id }  # json only
//	  - paths: ["api/openapi.yaml"]
//	    strategy: text
//	    allow_auto_merge: false   # read and kept in Options; core.MergeRule gets true in v0.1
//	retention:
//	  - paths: ["topics/*/state/**"]
//	    keep_versions: 20         # at least one of keep_versions / keep_days, each >= 1 (D27)
//	    keep_days: 7
//	    export: skip              # the only value, and the default (D28)
//
// paths is a list of patterns (a single string is also accepted); each
// pattern becomes one compiled rule, so Ord counts patterns from 1 in file
// order. A missing or empty file, or a missing section, means no rules: text
// for every path, every version kept.

// Config is a parsed .hum/merge.yaml: the core.HumConfig plus what the
// merge_rules.options column holds but core.MergeRule has no field for.
type Config struct {
	core.HumConfig
	// Options is index-aligned with MergeRules.
	Options []RuleOptions
}

// RuleOptions are the per-rule settings beyond pattern and strategy.
type RuleOptions struct {
	Command        string            // regenerate: command the agent reruns
	ArrayKeys      map[string]string // json: array field -> key field
	AllowAutoMerge bool              // as written, default true (core uses true in v0.1)
	Line           int               // line of the pattern in the file
}

// JSON returns the merge_rules.options value for these options, or nil when
// there is nothing to store. Keys are snake_case like the file.
func (o RuleOptions) JSON() []byte {
	m := map[string]any{}
	if o.Command != "" {
		m["command"] = o.Command
	}
	if len(o.ArrayKeys) > 0 {
		m["array_keys"] = o.ArrayKeys
	}
	if !o.AllowAutoMerge {
		m["allow_auto_merge"] = false
	}
	if len(m) == 0 {
		return nil
	}
	b, _ := json.Marshal(m) // map[string]any of strings and bools cannot fail
	return b
}

// ConfigParser implements core.HumConfigParser.
type ConfigParser struct{}

var _ core.HumConfigParser = ConfigParser{}

// Parse implements core.HumConfigParser.
func (ConfigParser) Parse(repo string, data []byte) (core.HumConfig, error) {
	c, err := ParseConfig(repo, data)
	if err != nil {
		return core.HumConfig{}, err
	}
	return c.HumConfig, nil
}

// OptionsJSON returns the merge_rules.options value of every compiled rule
// of the config, index-aligned with Parse's MergeRules (nil where a rule has
// none). The merge engine reaches it through an optional interface, since
// core.HumConfigParser returns only core.HumConfig.
func (ConfigParser) OptionsJSON(repo string, data []byte) ([][]byte, error) {
	c, err := ParseConfig(repo, data)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, len(c.Options))
	for i, o := range c.Options {
		out[i] = o.JSON()
	}
	return out, nil
}

// MaxConfigSize is the largest .hum/merge.yaml accepted.
const MaxConfigSize = 256 << 10

// MaxKeepDays is the largest keep_days a retention rule accepts (100
// years). Both config parsers (this one and pgcore's) enforce it. More
// than that is "keep forever" in practice, and without a cap
// keep_days * 24h overflowed a time.Duration past 106751 days.
const MaxKeepDays = 36500

// ParseConfig parses and validates the config of repo ("/kb/"). Errors are
// *core.Error with code INVALID_ARGUMENT and *core.ConfigInvalidDetails.
func ParseConfig(repo string, data []byte) (*Config, error) {
	file := configFile(repo)
	if len(data) > MaxConfigSize {
		return nil, configErr(file, 1, "", "syntax", fmt.Sprintf("file is larger than %d bytes", MaxConfigSize))
	}
	root, err := parseYAML(data)
	if err != nil {
		ye := err.(*yamlError)
		return nil, configErr(file, ye.line, "", "syntax", ye.msg)
	}
	c := &Config{}
	switch root.kind {
	case yNull:
		return c, nil
	case yMap:
	default:
		return nil, configErr(file, root.line, "", "syntax", "the file must be a mapping with rules: and retention:")
	}
	for i, key := range root.keys {
		val, line := root.vals[i], root.klines[i]
		switch key {
		case "rules":
			if err := c.compileRules(file, val, line); err != nil {
				return nil, err
			}
		case "retention":
			if err := c.compileRetention(file, val, line); err != nil {
				return nil, err
			}
		default:
			return nil, configErr(file, line, key, "unknown_field", "known sections are rules and retention")
		}
	}
	return c, nil
}

func configFile(repo string) string {
	if !strings.HasPrefix(repo, "/") {
		repo = "/" + repo
	}
	if !strings.HasSuffix(repo, "/") {
		repo += "/"
	}
	return repo + core.HumConfigFile
}

func configErr(file string, line int, field, reason, msg string) error {
	if line < 1 {
		line = 1
	}
	where := file + ":" + strconv.Itoa(line)
	if field != "" {
		where += " " + field
	}
	return &core.Error{
		Code:    apierr.InvalidArgument,
		Message: where + ": " + msg,
		Details: &core.ConfigInvalidDetails{File: file, Line: line, Field: field, Reason: reason},
	}
}

// entries returns the list items of a section; null is an empty list.
func entries(file, section string, n *ynode, line int) ([]*ynode, error) {
	switch n.kind {
	case yNull:
		return nil, nil
	case ySeq:
		return n.items, nil
	}
	return nil, configErr(file, line, section, "bad_value", section+" must be a list")
}

// fields checks an entry is a mapping with only the allowed keys.
func fields(file, field string, n *ynode, allowed ...string) error {
	if n.kind != yMap {
		return configErr(file, n.line, field, "bad_value", "each entry must be a mapping")
	}
	for i, k := range n.keys {
		ok := false
		for _, a := range allowed {
			ok = ok || k == a
		}
		if !ok {
			return configErr(file, n.klines[i], field+"."+k, "unknown_field", "allowed fields: "+strings.Join(allowed, ", "))
		}
	}
	return nil
}

type pattern struct {
	value string
	line  int
}

func patterns(file, field string, entry *ynode) ([]pattern, error) {
	v, line, ok := entry.get("paths")
	if !ok {
		return nil, configErr(file, entry.line, field+".paths", "bad_value", "paths is required")
	}
	var items []*ynode
	switch v.kind {
	case yScalar:
		items = []*ynode{v}
	case ySeq:
		items = v.items
	default:
		return nil, configErr(file, line, field+".paths", "bad_value", "paths must be a list of patterns")
	}
	if len(items) == 0 {
		return nil, configErr(file, line, field+".paths", "bad_value", "paths must not be empty")
	}
	out := make([]pattern, 0, len(items))
	for j, it := range items {
		f := fmt.Sprintf("%s.paths[%d]", field, j)
		if it.kind != yScalar {
			return nil, configErr(file, it.line, f, "bad_pattern", "a pattern must be a string")
		}
		if why := checkPattern(it.value); why != "" {
			return nil, configErr(file, it.line, f, "bad_pattern", why)
		}
		out = append(out, pattern{it.value, it.line})
	}
	return out, nil
}

var strategyNames = map[string]core.Strategy{
	"text":       core.StrategyText,
	"append":     core.StrategyAppend,
	"regenerate": core.StrategyRegenerate,
	"json":       core.StrategyJSON,
	"ast":        core.StrategyAST,
	"none":       core.StrategyNone,
}

// StrategyName returns the API name of a strategy ("text", "append", ...), or
// "" for a value core does not define.
func StrategyName(s core.Strategy) string {
	for name, v := range strategyNames {
		if v == s {
			return name
		}
	}
	return ""
}

func (c *Config) compileRules(file string, section *ynode, line int) error {
	list, err := entries(file, "rules", section, line)
	if err != nil {
		return err
	}
	for i, e := range list {
		field := fmt.Sprintf("rules[%d]", i)
		if err := fields(file, field, e, "paths", "strategy", "command", "array_keys", "allow_auto_merge"); err != nil {
			return err
		}
		pats, err := patterns(file, field, e)
		if err != nil {
			return err
		}
		sv, sline, ok := e.get("strategy")
		if !ok {
			return configErr(file, e.line, field+".strategy", "bad_value", "strategy is required: text, append, none, regenerate, json or ast")
		}
		strategy, known := strategyNames[sv.value]
		if sv.kind != yScalar || !known {
			return configErr(file, sline, field+".strategy", "bad_value", fmt.Sprintf("unknown strategy %q: use text, append, none, regenerate, json or ast", sv.value))
		}
		opts := RuleOptions{AllowAutoMerge: true}
		if v, l, ok := e.get("command"); ok {
			if strategy != core.StrategyRegenerate {
				return configErr(file, l, field+".command", "bad_value", "command is only used with strategy regenerate")
			}
			if v.kind != yScalar || strings.TrimSpace(v.value) == "" {
				return configErr(file, l, field+".command", "bad_value", "command must be a non-empty string")
			}
			opts.Command = v.value
		}
		if v, l, ok := e.get("array_keys"); ok {
			if strategy != core.StrategyJSON {
				return configErr(file, l, field+".array_keys", "bad_value", "array_keys is only used with strategy json")
			}
			if v.kind != yMap {
				return configErr(file, l, field+".array_keys", "bad_value", "array_keys must be a mapping of array field to key field")
			}
			opts.ArrayKeys = make(map[string]string, len(v.keys))
			for k, key := range v.keys {
				kv := v.vals[k]
				if kv.kind != yScalar || kv.value == "" {
					return configErr(file, v.klines[k], field+".array_keys."+key, "bad_value", "the key field must be a string")
				}
				opts.ArrayKeys[key] = kv.value
			}
		}
		if v, l, ok := e.get("allow_auto_merge"); ok {
			b, ok := boolValue(v)
			if !ok {
				return configErr(file, l, field+".allow_auto_merge", "bad_value", "allow_auto_merge must be true or false")
			}
			opts.AllowAutoMerge = b
		}
		for _, p := range pats {
			c.MergeRules = append(c.MergeRules, core.MergeRule{
				Pattern:        p.value,
				Strategy:       strategy,
				AllowAutoMerge: true, // reserved; always true in v0.1 (core.MergeRule)
			})
			o := opts
			o.Line = p.line
			c.Options = append(c.Options, o)
		}
	}
	return nil
}

func (c *Config) compileRetention(file string, section *ynode, line int) error {
	list, err := entries(file, "retention", section, line)
	if err != nil {
		return err
	}
	for i, e := range list {
		field := fmt.Sprintf("retention[%d]", i)
		if err := fields(file, field, e, "paths", "keep_versions", "keep_days", "export"); err != nil {
			return err
		}
		pats, err := patterns(file, field, e)
		if err != nil {
			return err
		}
		keepVersions, err := keepValue(file, field, e, "keep_versions")
		if err != nil {
			return err
		}
		keepDays, err := keepValue(file, field, e, "keep_days")
		if err != nil {
			return err
		}
		if keepVersions == 0 && keepDays == 0 {
			return configErr(file, e.line, field, "missing_keep", "set keep_versions, keep_days or both")
		}
		if v, l, ok := e.get("export"); ok && (v.kind != yScalar || v.value != "skip") {
			return configErr(file, l, field+".export", "bad_value", "export must be skip (the only value for now)")
		}
		for _, p := range pats {
			c.Retention = append(c.Retention, core.RetentionRule{
				Ord:          len(c.Retention) + 1,
				Pattern:      p.value,
				KeepVersions: keepVersions,
				KeepDays:     keepDays,
				Export:       core.ExportSkip,
				Line:         p.line,
			})
		}
	}
	return nil
}

// keepValue reads keep_versions or keep_days: absent is 0 ("no limit by
// this"), otherwise an integer >= 1 and <= MaxInt32 (an int column);
// keep_days also <= MaxKeepDays.
func keepValue(file, field string, e *ynode, key string) (int, error) {
	v, l, ok := e.get(key)
	if !ok {
		return 0, nil
	}
	if v.kind != yScalar || v.quoted {
		return 0, configErr(file, l, field+"."+key, "bad_value", key+" must be a whole number")
	}
	n, err := strconv.ParseInt(v.value, 10, 64)
	if err != nil {
		return 0, configErr(file, l, field+"."+key, "bad_value", key+" must be a whole number")
	}
	if n < 1 {
		return 0, configErr(file, l, field+"."+key, "below_minimum", key+" must be at least 1")
	}
	if n > math.MaxInt32 {
		return 0, configErr(file, l, field+"."+key, "bad_value", key+" is too large")
	}
	if key == "keep_days" && n > MaxKeepDays {
		return 0, configErr(file, l, field+"."+key, "bad_value", fmt.Sprintf("keep_days must be at most %d", MaxKeepDays))
	}
	return int(n), nil
}

func boolValue(n *ynode) (bool, bool) {
	if n.kind != yScalar || n.quoted {
		return false, false
	}
	switch n.value {
	case "true", "True", "TRUE":
		return true, true
	case "false", "False", "FALSE":
		return false, true
	}
	return false, false
}

// SameRetention reports whether two compiled retention sections are the same
// rules, ignoring line numbers. Merge uses it for D30: a draft whose retention
// section compiles differently from main's needs admin.
func SameRetention(a, b []core.RetentionRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Ord != y.Ord || x.Pattern != y.Pattern || x.KeepVersions != y.KeepVersions ||
			x.KeepDays != y.KeepDays || x.Export != y.Export {
			return false
		}
	}
	return true
}
