package policy

import (
	"sort"
	"strings"

	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// The three decisions follow 13.3 steps 3-5 in order (D43):
//
//  1. the key's paths cover the path, else DenyPaths (always 403, never
//     concealed, so a key cannot probe for concealed names outside its paths);
//  2. LevelOf(path) <= c.MaxLevel, else DenyLevel;
//  3. session keys only: the agent condition of the longest matching rule
//     (deny fails; labels needs every required pair in c.Labels), else
//     DenyAgent.
//
// A path without trailing "/" may name a file or a directory: "/r/secret"
// is the directory /r/secret/ when the caller means the directory. So
// steps 2 and 3 judge both path and path+"/": the level is the higher of
// the two, and the agent condition must pass for both. A file such as
// /r/secret.md, or a sibling /r/secretx, is unaffected, since only a rule
// at exactly path+"/" can make the two differ. Step 1 stays on path.
//
// On a read, a DenyLevel or DenyAgent on a level with Conceal sets
// Decision.Conceal; writes never conceal. PathLevel is that higher level
// (LevelOf(path), or LevelOf(path+"/") when higher), and Conceal follows
// it.
// Ops are not checked here: OP_FORBIDDEN / MERGE_NOT_ALLOWED stay with
// auth.CheckOp at the caller, as Decision has no reason for them. OpAdmin
// does not bypass anything (D43 Q4).

// CanRead decides whether c may read path (a file, or a directory with its
// trailing "/").
func CanRead(c core.Caller, snap core.PolicySnapshot, lc core.LevelConfig, path string) core.Decision {
	return decide(c, snap, lc, path, core.OpRead)
}

// CanWrite decides whether c may write path. Writes never conceal: a denial
// is 403 PATH_FORBIDDEN, with the levels in the details only for DenyLevel
// on a level without Conceal.
func CanWrite(c core.Caller, snap core.PolicySnapshot, lc core.LevelConfig, path string) core.Decision {
	return decide(c, snap, lc, path, core.OpWrite)
}

// CanReadDir decides whether directory dir is visible to c: shown in its
// parent's listing and listable itself (what pgcore's dirVisible answered
// from paths alone). dir may be given with or without its trailing "/".
//
// The directory is visible when CanRead allows dir itself, or when
// something below it is readable: a key prefix under dir, or (for session
// keys, whose agent condition can be relaxed by a deeper rule) a rule
// prefix under dir that the key covers. Levels never drop below a parent
// (Q2), so a deeper point can only pass where dir failed on paths or on the
// agent condition, never on the level.
//
// When dir is not visible the decision is that of dir itself, so the caller
// answers 403 (DenyPaths, or no Conceal) or leaves it out / 404 (Conceal).
// Callers listing entries leave out every subdirectory that is not OK, as
// 13.3 says ("没权限的子目录直接不出现").
func CanReadDir(c core.Caller, snap core.PolicySnapshot, lc core.LevelConfig, dir string) core.Decision {
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	d := decide(c, snap, lc, dir, core.OpRead)
	if d.OK {
		return d
	}
	// Paths first: it is the cheap check and fails for most candidates.
	ok := func(p string) bool {
		return auth.Covers(c.Paths, p) && decide(c, snap, lc, p, core.OpRead).OK
	}
	for _, p := range c.Paths {
		if len(p) > len(dir) && strings.HasPrefix(p, dir) && ok(p) {
			return allow(d)
		}
	}
	if c.Kind == core.KeySession {
		if s, isOurs := snap.(*snapshot); isOurs {
			ps := s.prefixes
			for i := sort.SearchStrings(ps, dir); i < len(ps) && strings.HasPrefix(ps[i], dir); i++ {
				if ps[i] != dir && ok(ps[i]) {
					return allow(d)
				}
			}
		}
	}
	return d
}

func allow(d core.Decision) core.Decision {
	return core.Decision{OK: true, Need: d.Need, PathLevel: d.PathLevel}
}

func decide(c core.Caller, snap core.PolicySnapshot, lc core.LevelConfig, path string, need core.Op) core.Decision {
	l := snap.LevelOf(path)
	dl, dAgent, dLabels, asDir := asDirectory(snap, path)
	if asDir && dl > l {
		l = dl
	}
	d := core.Decision{Need: need, PathLevel: l}
	if !auth.Covers(c.Paths, path) {
		d.Reason = core.DenyPaths
		return d
	}
	switch {
	case l > c.MaxLevel:
		d.Reason = core.DenyLevel
	case c.Kind == core.KeySession && (!agentPasses(snap, c.Labels, path) ||
		asDir && !rulePasses(dAgent, dLabels, c.Labels)):
		d.Reason = core.DenyAgent
	default:
		d.OK = true
		return d
	}
	d.Conceal = need == core.OpRead && concealed(lc, l)
	return d
}

// asDirectory returns the level and agent condition of path read as a
// directory (path+"/"). found is false when path already ends in "/" (or
// is empty), or, for this package's snapshot, when no rule sits at exactly
// path+"/" (then path+"/" resolves to the same node as path) or path is not
// canonical (LevelOf and AgentRule of path already fail closed).
func asDirectory(snap core.PolicySnapshot, path string) (l core.Level, agent core.AgentRead, labels map[string]string, found bool) {
	if path == "" || strings.HasSuffix(path, "/") {
		return 0, 0, nil, false
	}
	if s, ours := snap.(*snapshot); ours {
		if !auth.Canonical(path) {
			return 0, 0, nil, false
		}
		n := s.exactDir(path)
		if n == nil {
			return 0, 0, nil, false
		}
		return n.level, n.agent, n.labels, true
	}
	dir := path + "/"
	agent, labels = snap.AgentRule(dir)
	return snap.LevelOf(dir), agent, labels, true
}

func agentPasses(snap core.PolicySnapshot, have map[string]string, path string) bool {
	rule, want := snap.AgentRule(path)
	return rulePasses(rule, want, have)
}

func rulePasses(rule core.AgentRead, want, have map[string]string) bool {
	switch rule {
	case core.AgentAllow:
		return true
	case core.AgentLabels:
		if len(want) == 0 {
			return false // cannot happen after Compile; fail closed
		}
		for k, v := range want {
			if got, ok := have[k]; !ok || got != v {
				return false
			}
		}
		return true
	default: // AgentDeny, or anything unknown: fail closed
		return false
	}
}

// concealed reports whether level l is concealed. A level missing from the
// config (humd refuses to start with one, 13.4) is treated as concealed:
// fail closed.
func concealed(lc core.LevelConfig, l core.Level) bool {
	for _, d := range lc.Levels {
		if d.ID == l {
			return d.Conceal
		}
	}
	return true
}
