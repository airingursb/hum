// Package policy compiles the per-repo confidentiality policies
// (/<repo>/.hum/policy.yaml, 13.2) into a snapshot that answers "what level
// and agent condition does this path have", and makes the single read and
// write decision on top of it (13.3, DECISIONS D43). It is pure: no
// database, no I/O. pgcore, the event filter in internal/store and the
// verify job all call it, so there is one decision.
//
// Types and their documented semantics live in internal/core/policy.go
// (PolicySnapshot, Decision, DenyReason); this package only implements them.
package policy

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// Policy files whose level is raised to the highest level their repo's
// policy names (core.PolicySnapshot.LevelOf, D43 Q2).
const (
	policyFileSuffix = "/" + core.HumPolicyFile // "/.hum/policy.yaml"
	mergeFileSuffix  = "/.hum/merge.yaml"
)

// node is the resolved state at one directory prefix: a rule prefix, or the
// root of a repo that has a policy.
type node struct {
	level  core.Level        // effective level (inheritance already resolved)
	agent  core.AgentRead    // effective agent condition
	labels map[string]string // agent == core.AgentLabels; never modified after Compile
}

// repoInfo is what the policy-file exception needs per repo.
type repoInfo struct {
	maxLevel core.Level // highest level the repo's policy file names
	named    bool       // the policy file names at least one level
}

// snapshot implements core.PolicySnapshot.
type snapshot struct {
	version  int64
	deflt    core.Level           // LevelConfig.Default
	nodes    map[string]*node     // key: absolute prefix ending in "/"
	repos    map[string]*repoInfo // key: repo name
	prefixes []string             // keys of nodes, sorted; for CanReadDir
}

var _ core.PolicySnapshot = (*snapshot)(nil)

// Compile builds a snapshot from the current policy of every repo. ps holds
// at most one HumPolicy per repo; repos without one get LevelConfig.Default
// everywhere and agent_read: allow.
//
// Compile re-checks what HumPolicyParser promises, so a snapshot never
// holds a rule it could not decide on. A violation is INVALID_ARGUMENT with
// *core.ConfigInvalidDetails (File = /<repo>/.hum/policy.yaml, Line = 1
// since compiled rules carry no line, Field = "rules[i].<field>"):
//
//   - unknown_level: a level id not in lc.Levels;
//   - below_parent_level: a rule whose level is lower than the effective
//     level of its parent directory (the nearest shorter rule with a level,
//     else the repo default, else lc.Default);
//   - missing_labels: agent_read: labels with no labels;
//   - bad_value: a repo name with "/", a prefix that is not canonical, not a
//     directory or not under /<repo>/, the same prefix twice, an unknown
//     agent_read value, or two policies for one repo.
//
// AgentRead 0 in a rule means "not given": the rule inherits the agent
// condition of its parent rule (allow at the repo root). Only an explicit
// AgentAllow relaxes a parent's labels or deny.
func Compile(lc core.LevelConfig, version int64, ps []core.HumPolicy) (core.PolicySnapshot, error) {
	known := make(map[core.Level]bool, len(lc.Levels))
	for _, d := range lc.Levels {
		known[d.ID] = true
	}
	s := &snapshot{
		version: version,
		deflt:   lc.Default,
		nodes:   map[string]*node{},
		repos:   map[string]*repoInfo{},
	}
	for _, p := range ps {
		if err := s.addRepo(p, known); err != nil {
			return nil, err
		}
	}
	s.prefixes = make([]string, 0, len(s.nodes))
	for k := range s.nodes {
		s.prefixes = append(s.prefixes, k)
	}
	slices.Sort(s.prefixes)
	return s, nil
}

func (s *snapshot) addRepo(p core.HumPolicy, known map[core.Level]bool) error {
	file := "/" + p.Repo + "/" + core.HumPolicyFile
	if p.Repo == "" || strings.Contains(p.Repo, "/") || !auth.Canonical("/"+p.Repo+"/") {
		return invalid(file, "", "bad_value", fmt.Sprintf("bad repo name %q", p.Repo))
	}
	if _, dup := s.repos[p.Repo]; dup {
		return invalid(file, "", "bad_value", "two policies for repo "+p.Repo)
	}
	root := "/" + p.Repo + "/"
	info := &repoInfo{}
	rootLevel := s.deflt
	if p.Default != nil {
		if !known[*p.Default] {
			return invalid(file, "classification", "unknown_level", "unknown level "+strconv.Itoa(int(*p.Default)))
		}
		rootLevel = *p.Default
		info.note(*p.Default)
	}

	// Validate every rule first, then resolve parents shortest-first so a
	// parent is always resolved before its children.
	idx := make(map[string]int, len(p.Rules))
	for i, r := range p.Rules {
		f := "rules[" + strconv.Itoa(i) + "]."
		switch {
		case !strings.HasSuffix(r.Prefix, "/") || !auth.Canonical(r.Prefix):
			return invalid(file, f+"prefix", "bad_value", fmt.Sprintf("prefix %q must be an absolute directory ending in /", r.Prefix))
		case !strings.HasPrefix(r.Prefix, root):
			return invalid(file, f+"prefix", "bad_value", fmt.Sprintf("prefix %q is outside %s", r.Prefix, root))
		}
		if j, dup := idx[r.Prefix]; dup {
			return invalid(file, f+"prefix", "bad_value", fmt.Sprintf("prefix %q repeats rules[%d]", r.Prefix, j))
		}
		idx[r.Prefix] = i
		if r.Level != nil {
			if !known[*r.Level] {
				return invalid(file, f+"classification", "unknown_level", "unknown level "+strconv.Itoa(int(*r.Level)))
			}
			info.note(*r.Level)
		}
		switch r.AgentRead {
		case 0, core.AgentAllow, core.AgentDeny:
		case core.AgentLabels:
			if len(r.AgentLabels) == 0 {
				return invalid(file, f+"agent_read_labels", "missing_labels", "agent_read: labels needs agent_read_labels")
			}
		default:
			return invalid(file, f+"agent_read", "bad_value", "unknown agent_read "+strconv.Itoa(int(r.AgentRead)))
		}
	}

	order := make([]int, len(p.Rules))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return len(p.Rules[a].Prefix) - len(p.Rules[b].Prefix) })

	rootNode := &node{level: rootLevel, agent: core.AgentAllow}
	local := map[string]*node{}
	for _, i := range order {
		r := p.Rules[i]
		parent := rootNode
		// Nearest shorter rule prefix; the repo root otherwise. A rule at the
		// repo root itself has the repo default as its parent.
		for j := len(r.Prefix) - 2; j >= len(root)-1; j-- {
			if r.Prefix[j] == '/' {
				if n, ok := local[r.Prefix[:j+1]]; ok {
					parent = n
					break
				}
			}
		}
		n := &node{level: parent.level, agent: parent.agent, labels: parent.labels}
		if r.Level != nil {
			if *r.Level < parent.level {
				return invalid(file, "rules["+strconv.Itoa(i)+"].classification", "below_parent_level",
					fmt.Sprintf("%s has level %d, below its parent's %d", r.Prefix, *r.Level, parent.level))
			}
			n.level = *r.Level
		}
		if r.AgentRead != 0 {
			n.agent, n.labels = r.AgentRead, nil
			if r.AgentRead == core.AgentLabels {
				n.labels = cloneLabels(r.AgentLabels)
			}
		}
		local[r.Prefix] = n
	}
	if _, ok := local[root]; !ok {
		local[root] = rootNode
	}
	for k, n := range local {
		s.nodes[k] = n
	}
	s.repos[p.Repo] = info
	return nil
}

func (r *repoInfo) note(l core.Level) {
	if !r.named || l > r.maxLevel {
		r.maxLevel, r.named = l, true
	}
}

func cloneLabels(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func invalid(file, field, reason, msg string) error {
	where := file + ":1"
	if field != "" {
		where += " " + field
	}
	return &core.Error{
		Code:    apierr.InvalidArgument,
		Message: where + ": " + msg,
		Details: &core.ConfigInvalidDetails{File: file, Line: 1, Field: field, Reason: reason},
	}
}

// lookup returns the node of the longest prefix of path that is a rule or a
// repo root, or nil. Map lookups on substrings do not allocate.
func (s *snapshot) lookup(path string) *node {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			if n, ok := s.nodes[path[:i+1]]; ok {
				return n
			}
		}
	}
	return nil
}

// LevelOf implements core.PolicySnapshot. Paths are compared as strings
// (case-sensitive, like auth.Covers); a directory is asked about with its
// trailing "/".
func (s *snapshot) LevelOf(path string) core.Level {
	l := s.deflt
	if n := s.lookup(path); n != nil {
		l = n.level
	}
	if repo, ok := policyFileRepo(path); ok {
		if info := s.repos[repo]; info != nil && info.named && info.maxLevel > l {
			l = info.maxLevel
		}
	}
	return l
}

// policyFileRepo reports whether path is exactly /<repo>/.hum/policy.yaml
// or /<repo>/.hum/merge.yaml, and which repo.
func policyFileRepo(path string) (string, bool) {
	var rest string
	switch {
	case strings.HasSuffix(path, policyFileSuffix):
		rest = path[:len(path)-len(policyFileSuffix)]
	case strings.HasSuffix(path, mergeFileSuffix):
		rest = path[:len(path)-len(mergeFileSuffix)]
	default:
		return "", false
	}
	if len(rest) < 2 || rest[0] != '/' || strings.IndexByte(rest[1:], '/') >= 0 {
		return "", false
	}
	return rest[1:], true
}

// AgentRule implements core.PolicySnapshot. The returned map is shared by
// the snapshot and must not be modified.
func (s *snapshot) AgentRule(path string) (core.AgentRead, map[string]string) {
	if n := s.lookup(path); n != nil {
		return n.agent, n.labels
	}
	return core.AgentAllow, nil
}

func (s *snapshot) Version() int64 { return s.version }
