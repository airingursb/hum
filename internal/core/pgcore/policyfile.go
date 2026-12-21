package pgcore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// The policy file is /<repo>/.hum/policy.yaml (core.HumPolicyFile, 13.2,
// D43). Both top-level keys are optional:
//
//	classification: internal          # repo default; omitted = LevelConfig.Default
//	rules:
//	  - prefix: /kb/meetings/          # absolute, a directory under this repo
//	    classification: restricted     # omitted = inherit from the parent prefix
//	    agent_read: labels             # allow | labels | deny; omitted = inherit
//	    agent_read_labels: { account: compliant }  # only with agent_read: labels
//	  - prefix: /kb/meetings/public-notes/
//	    agent_read: allow
//
// Prefixes are written as they are stored in policy_rules (13.2): absolute,
// ending in "/", under /<repo>/ (the repo root itself is allowed).
//
// Level names come from the deployment level config (LevelConfig.Levels,
// matched by Name, case-sensitive). v0.2 has directory prefixes only: no
// wildcards. A missing or empty file, or an empty rules: list, is a policy
// with no rules.
//
// Errors are *core.Error with INVALID_ARGUMENT and *core.ConfigInvalidDetails
// (docs/errors.md): syntax for YAML that does not parse or uses anchors,
// aliases, custom tags, duplicate keys or several documents; unknown_field
// for a key not listed above; unknown_level for a level name not in the
// config; below_parent_level for a rule whose level is lower than its
// parent's (the nearest shorter rule prefix with a level, else the repo
// classification, else LevelConfig.Default; D43 Q2); missing_labels for
// agent_read: labels without labels; bad_value for everything else (a
// prefix that is relative, not a directory, not canonical, outside the
// repo, or written twice; an unknown agent_read; agent_read_labels
// without agent_read: labels; a value of the wrong shape). Line is the line of the key at
// fault, Field its dotted path ("rules[1].classification"), matching the
// fields policy.Compile reports for the same faults.

// PolicyParser parses /<repo>/.hum/policy.yaml. It implements
// core.HumPolicyParser; its output feeds policy.Compile.
type PolicyParser struct{}

var _ core.HumPolicyParser = PolicyParser{}

// MaxPolicySize is the largest .hum/policy.yaml accepted, the same bound as
// .hum/merge.yaml.
const MaxPolicySize = 256 << 10

var agentReadNames = map[string]core.AgentRead{
	"allow":  core.AgentAllow,
	"labels": core.AgentLabels,
	"deny":   core.AgentDeny,
}

// policyErr builds the INVALID_ARGUMENT error for file. Line is at least 1.
func policyErr(file string, line int, field, reason, msg string) error {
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

// Parse implements core.HumPolicyParser. repo is the repo prefix ("/kb/");
// the bare name ("kb") is accepted too. HumPolicy.Repo is the bare name and
// every PolicyRule.Prefix is the absolute prefix as written
// ("/kb/meetings/"), as policy.Compile wants. Rules keep file order.
func (PolicyParser) Parse(repo string, data []byte, lc core.LevelConfig) (core.HumPolicy, error) {
	name := strings.Trim(repo, "/")
	file := "/" + name + "/" + core.HumPolicyFile
	out := core.HumPolicy{Repo: name}
	if name == "" || strings.Contains(name, "/") || !auth.Canonical("/"+name+"/") {
		return core.HumPolicy{}, policyErr(file, 1, "", "bad_value", fmt.Sprintf("bad repo name %q", repo))
	}
	if len(data) > MaxPolicySize {
		return core.HumPolicy{}, policyErr(file, 1, "", "syntax", fmt.Sprintf("file is larger than %d bytes", MaxPolicySize))
	}
	root, err := decodeOneDoc(data)
	if err != nil {
		return core.HumPolicy{}, policyErr(file, yamlErrLine(err), "", "syntax", yamlErrMsg(err))
	}
	if root == nil {
		return out, nil // empty file or only comments
	}
	if err := checkPlainYAML(root); err != nil {
		var pe *plainErr
		errors.As(err, &pe)
		return core.HumPolicy{}, policyErr(file, pe.line, "", "syntax", pe.msg)
	}
	switch {
	case isNull(root):
		return out, nil
	case root.Kind != yaml.MappingNode:
		return core.HumPolicy{}, policyErr(file, root.Line, "", "syntax", "the file must be a mapping with classification: and rules:")
	}

	levels := make(map[string]core.Level, len(lc.Levels))
	for _, d := range lc.Levels {
		if _, dup := levels[d.Name]; !dup {
			levels[d.Name] = d.ID
		}
	}
	p := &policyFile{file: file, root: "/" + name + "/", levels: levels, lc: lc}

	var rulesNode *yaml.Node
	var rulesLine int
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		switch k.Value {
		case "classification":
			l, err := p.level(k, v, "classification")
			if err != nil {
				return core.HumPolicy{}, err
			}
			out.Default = &l
			p.defaultLine = k.Line
		case "rules":
			rulesNode, rulesLine = v, k.Line
		default:
			return core.HumPolicy{}, policyErr(file, k.Line, k.Value, "unknown_field", "known keys are classification and rules")
		}
	}
	if rulesNode != nil {
		rules, err := p.rules(rulesNode, rulesLine)
		if err != nil {
			return core.HumPolicy{}, err
		}
		out.Rules = rules
		if err := p.checkParents(out); err != nil {
			return core.HumPolicy{}, err
		}
	}
	return out, nil
}

type policyFile struct {
	file        string
	root        string // "/kb/"
	levels      map[string]core.Level
	lc          core.LevelConfig
	defaultLine int
	// classLines[i] is the line of rules[i].classification, 0 when absent.
	classLines []int
}

// level reads a level name (a plain string) into its id.
func (p *policyFile) level(k, v *yaml.Node, field string) (core.Level, error) {
	if v.Kind != yaml.ScalarNode || v.Tag != "!!str" || v.Value == "" {
		return 0, policyErr(p.file, k.Line, field, "bad_value", field+" must be a level name")
	}
	l, ok := p.levels[v.Value]
	if !ok {
		names := make([]string, 0, len(p.lc.Levels))
		for _, d := range p.lc.Levels {
			names = append(names, d.Name)
		}
		return 0, policyErr(p.file, k.Line, field, "unknown_level",
			fmt.Sprintf("unknown level %q: use %s", v.Value, strings.Join(names, ", ")))
	}
	return l, nil
}

func (p *policyFile) rules(n *yaml.Node, line int) ([]core.PolicyRule, error) {
	if isNull(n) {
		return nil, nil
	}
	if n.Kind != yaml.SequenceNode {
		return nil, policyErr(p.file, line, "rules", "bad_value", "rules must be a list")
	}
	out := make([]core.PolicyRule, 0, len(n.Content))
	p.classLines = make([]int, 0, len(n.Content))
	seen := make(map[string]int, len(n.Content))
	for i, e := range n.Content {
		pre := "rules[" + strconv.Itoa(i) + "]"
		if e.Kind != yaml.MappingNode {
			return nil, policyErr(p.file, e.Line, pre, "bad_value", "each rule must be a mapping")
		}
		var r core.PolicyRule
		var prefixSeen bool
		var agentLine, labelsLine, classLine int
		var labels map[string]string
		for j := 0; j+1 < len(e.Content); j += 2 {
			k, v := e.Content[j], e.Content[j+1]
			f := pre + "." + k.Value
			switch k.Value {
			case "prefix":
				abs, err := p.prefix(k, v, f)
				if err != nil {
					return nil, err
				}
				if first, dup := seen[abs]; dup {
					return nil, policyErr(p.file, k.Line, f, "bad_value",
						fmt.Sprintf("prefix %q repeats rules[%d]", v.Value, first))
				}
				seen[abs] = i
				r.Prefix, prefixSeen = abs, true
			case "classification":
				l, err := p.level(k, v, f)
				if err != nil {
					return nil, err
				}
				r.Level, classLine = &l, k.Line
			case "agent_read":
				a, ok := agentReadNames[v.Value]
				if v.Kind != yaml.ScalarNode || v.Tag != "!!str" || !ok {
					return nil, policyErr(p.file, k.Line, f, "bad_value", "agent_read must be allow, labels or deny")
				}
				r.AgentRead, agentLine = a, k.Line
			case "agent_read_labels":
				m, err := p.labels(k, v, f)
				if err != nil {
					return nil, err
				}
				labels, labelsLine = m, k.Line
			default:
				return nil, policyErr(p.file, k.Line, f, "unknown_field",
					"allowed fields: prefix, classification, agent_read, agent_read_labels")
			}
		}
		if !prefixSeen {
			return nil, policyErr(p.file, e.Line, pre+".prefix", "bad_value", "prefix is required")
		}
		switch {
		case r.AgentRead == core.AgentLabels && len(labels) == 0:
			return nil, policyErr(p.file, agentLine, pre+".agent_read_labels", "missing_labels",
				"agent_read: labels needs agent_read_labels with at least one label")
		case r.AgentRead == core.AgentLabels:
			r.AgentLabels = labels
		case labelsLine != 0:
			return nil, policyErr(p.file, labelsLine, pre+".agent_read_labels", "bad_value",
				"agent_read_labels is only used with agent_read: labels")
		}
		out = append(out, r)
		p.classLines = append(p.classLines, classLine)
	}
	return out, nil
}

// prefix checks a rule prefix: absolute, a directory (trailing "/"),
// canonical, no wildcard, under the repo root, and a valid directory path
// by the 6.2 rules (normPath: control characters, lengths, .git). A rule on
// .hum/ is allowed: it can only raise those files above their parent (Q2),
// and the policy file's own level stays at least the highest it names.
func (p *policyFile) prefix(k, v *yaml.Node, field string) (string, error) {
	if v.Kind != yaml.ScalarNode || v.Tag != "!!str" || v.Value == "" {
		return "", policyErr(p.file, k.Line, field, "bad_value", "prefix must be a directory such as "+p.root+"meetings/")
	}
	s := v.Value
	switch {
	case !strings.HasPrefix(s, "/"):
		return "", policyErr(p.file, k.Line, field, "bad_value",
			fmt.Sprintf("prefix %q must be absolute, such as %smeetings/", s, p.root))
	case !strings.HasSuffix(s, "/"):
		return "", policyErr(p.file, k.Line, field, "bad_value",
			fmt.Sprintf("prefix %q must be a directory ending in /", s))
	case strings.Contains(s, "*"):
		return "", policyErr(p.file, k.Line, field, "bad_value",
			fmt.Sprintf("prefix %q: wildcards are not supported", s))
	case !auth.Canonical(s):
		return "", policyErr(p.file, k.Line, field, "bad_value",
			fmt.Sprintf("prefix %q is not a canonical path (empty, . or .. segment, backslash, or not NFC)", s))
	case !strings.HasPrefix(s, p.root):
		return "", policyErr(p.file, k.Line, field, "bad_value",
			fmt.Sprintf("prefix %q is outside %s", s, p.root))
	}
	if _, err := normPath(s, true); err != nil {
		var ce *core.Error
		errors.As(err, &ce)
		return "", policyErr(p.file, k.Line, field, "bad_value", fmt.Sprintf("prefix %q: %s", s, ce.Message))
	}
	return s, nil
}

// labels reads agent_read_labels: a mapping of label to plain string value.
func (p *policyFile) labels(k, v *yaml.Node, field string) (map[string]string, error) {
	if v.Kind != yaml.MappingNode {
		return nil, policyErr(p.file, k.Line, field, "bad_value", "agent_read_labels must be a mapping of label to value")
	}
	m := make(map[string]string, len(v.Content)/2)
	for j := 0; j+1 < len(v.Content); j += 2 {
		lk, lv := v.Content[j], v.Content[j+1]
		if lk.Tag != "!!str" || lk.Value == "" {
			return nil, policyErr(p.file, lk.Line, field, "bad_value", "a label name must be a non-empty string")
		}
		if lv.Kind != yaml.ScalarNode || lv.Tag != "!!str" || lv.Value == "" {
			return nil, policyErr(p.file, lk.Line, field+"."+lk.Value, "bad_value",
				"a label value must be a non-empty string (quote values such as \"true\" or \"1\")")
		}
		m[lk.Value] = lv.Value
	}
	return m, nil
}

// checkParents applies D43 Q2: no rule's level is below its parent's. The
// parent is the nearest shorter rule prefix that sets a level (rules
// without a level inherit theirs), else the repo classification, else
// LevelConfig.Default. Rules are checked in file order, so the first
// offending rule in the file is reported whatever order prefixes come in.
func (p *policyFile) checkParents(h core.HumPolicy) error {
	set := make(map[string]core.Level, len(h.Rules))
	for _, r := range h.Rules {
		if r.Level != nil {
			set[r.Prefix] = *r.Level
		}
	}
	rootLevel := p.lc.Default
	if h.Default != nil {
		rootLevel = *h.Default
	}
	for i, r := range h.Rules {
		if r.Level == nil {
			continue
		}
		parent, from := rootLevel, "the repo classification"
		if h.Default == nil {
			from = "the deployment default"
		}
		for j := len(r.Prefix) - 2; j >= len(p.root)-1; j-- {
			if r.Prefix[j] != '/' {
				continue
			}
			if l, ok := set[r.Prefix[:j+1]]; ok {
				parent, from = l, r.Prefix[:j+1]
				break
			}
		}
		// A higher level id is more secret by definition, not by the
		// levels file: everything compares ids that way (13.4: a key reads
		// a path when its max_level >= the path's level), and the file
		// only names and configures each id. So there is no order to check
		// when loading it.
		if *r.Level < parent {
			return policyErr(p.file, p.classLines[i], "rules["+strconv.Itoa(i)+"].classification", "below_parent_level",
				fmt.Sprintf("%s has level %s, below %s (%s)", r.Prefix,
					p.levelName(*r.Level), p.levelName(parent), from))
		}
	}
	return nil
}

func (p *policyFile) levelName(l core.Level) string {
	for _, d := range p.lc.Levels {
		if d.ID == l {
			return d.Name
		}
	}
	return strconv.Itoa(int(l))
}

func isNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.Tag == "!!null"
}

// decodeOneDoc decodes exactly one YAML document. It returns nil for a file
// with no document (empty or comments only).
func decodeOneDoc(data []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	var extra yaml.Node
	switch err := dec.Decode(&extra); {
	case errors.Is(err, io.EOF):
	case err != nil:
		return nil, err
	default:
		return nil, &plainErr{line: extra.Line, msg: "the file must hold one YAML document"}
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	return doc.Content[0], nil
}

// plainErr is a YAML feature the policy file does not accept, or a second
// document.
type plainErr struct {
	line int
	msg  string
}

func (e *plainErr) Error() string { return fmt.Sprintf("line %d: %s", e.line, e.msg) }

// checkPlainYAML rejects what would make the file read differently between
// YAML parsers or hide what it says: anchors, aliases, custom tags, and
// duplicate mapping keys (yaml.v3 keeps both when decoding into a Node).
func checkPlainYAML(n *yaml.Node) error {
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return &plainErr{n.Line, "anchors and aliases are not supported"}
	}
	if n.Tag != "" && !strings.HasPrefix(n.Tag, "!!") || n.Tag == "!!binary" {
		return &plainErr{n.Line, fmt.Sprintf("tag %s is not supported", n.Tag)}
	}
	if n.Kind == yaml.MappingNode {
		keys := make(map[string]bool, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode {
				return &plainErr{k.Line, "mapping keys must be plain strings"}
			}
			if keys[k.Value] {
				return &plainErr{k.Line, fmt.Sprintf("duplicate key %q", k.Value)}
			}
			keys[k.Value] = true
		}
	}
	for _, c := range n.Content {
		if err := checkPlainYAML(c); err != nil {
			return err
		}
	}
	return nil
}

// yamlErrLine pulls the line out of a yaml.v3 error ("yaml: line 3: ...");
// 1 when it names none.
func yamlErrLine(err error) int {
	var pe *plainErr
	if errors.As(err, &pe) {
		return pe.line
	}
	line := 0
	var te *yaml.TypeError
	if errors.As(err, &te) && len(te.Errors) > 0 {
		_, _ = fmt.Sscanf(te.Errors[0], "line %d", &line)
	} else {
		_, _ = fmt.Sscanf(strings.TrimPrefix(err.Error(), "yaml: "), "line %d", &line)
	}
	if line < 1 {
		line = 1
	}
	return line
}

func yamlErrMsg(err error) string {
	var pe *plainErr
	if errors.As(err, &pe) {
		return pe.msg
	}
	msg := strings.TrimPrefix(err.Error(), "yaml: ")
	var n int
	if _, e := fmt.Sscanf(msg, "line %d:", &n); e == nil {
		if _, rest, ok := strings.Cut(msg, ": "); ok {
			msg = rest
		}
	}
	return msg
}
