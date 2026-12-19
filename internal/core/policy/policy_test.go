package policy

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func lv(l core.Level) *core.Level { return &l }

const (
	public     core.Level = 0
	internal   core.Level = 1
	restricted core.Level = 2
	secret     core.Level = 3 // a fourth level, not concealed, for the ordering cases
)

// testLevels is the default config plus a non-concealed level 3, so a
// level above restricted can show the "not concealed, 403 with levels"
// branch above a concealed one.
func testLevels() core.LevelConfig {
	lc := core.DefaultLevelConfig()
	lc.Levels = append(lc.Levels, core.LevelDef{ID: secret, Name: "secret"})
	return lc
}

// teamNotes is the 13.2 example, plus a deny directory and a second repo.
func teamNotes() []core.HumPolicy {
	return []core.HumPolicy{
		{
			Repo:    "tn",
			Default: lv(internal),
			Rules: []core.PolicyRule{
				{Prefix: "/tn/meetings/", Level: lv(restricted), AgentRead: core.AgentLabels, AgentLabels: map[string]string{"account": "compliant"}},
				{Prefix: "/tn/meetings/public-notes/", AgentRead: core.AgentAllow},
				{Prefix: "/tn/drafts/", AgentRead: core.AgentDeny},
				{Prefix: "/tn/open/", Level: lv(internal)},
				{Prefix: "/tn/vault/", Level: lv(secret)},
				{Prefix: "/tn/vault/inner/"}, // inherits secret, agent allow
				{Prefix: "/tn/meetings/q/"},  // no agent_read: inherits labels
			},
		},
		{Repo: "pub", Default: lv(public)},
	}
}

func mustCompile(t testing.TB, ps []core.HumPolicy) core.PolicySnapshot {
	t.Helper()
	s, err := Compile(testLevels(), 42, ps)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return s
}

func TestLevelOf(t *testing.T) {
	s := mustCompile(t, teamNotes())
	if s.Version() != 42 {
		t.Errorf("Version = %d", s.Version())
	}
	for _, tc := range []struct {
		name string
		path string
		want core.Level
	}{
		{"longest prefix", "/tn/meetings/2024/a.md", restricted},
		{"inherit level from shorter rule", "/tn/meetings/public-notes/a.md", restricted},
		{"repo default", "/tn/readme.md", internal},
		{"repo default under agent-only rule", "/tn/drafts/x", internal},
		{"deployment default for repo without policy", "/other/x", internal},
		{"deployment default at root", "/", internal},
		{"repo with public default", "/pub/x", public},
		{"prefix equals path", "/tn/meetings/", restricted},
		{"directory without trailing slash is a file in the parent", "/tn/meetings", internal},
		{"sibling with shared name prefix", "/tn/meetings2/x", internal},
		{"case differs: no match", "/tn/Meetings/x", internal},
		{"two-level inherit", "/tn/vault/inner/deep/x", secret},
		{"policy file: highest level in the file", "/tn/.hum/policy.yaml", secret},
		{"merge file: highest level in the file", "/tn/.hum/merge.yaml", secret},
		{"other .hum file: normal", "/tn/.hum/other.yaml", internal},
		{"policy file of repo without policy", "/other/.hum/policy.yaml", internal},
		{"policy file name nested deeper: normal", "/tn/sub/.hum/policy.yaml", internal},
		{"policy file of public repo", "/pub/.hum/policy.yaml", public},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.LevelOf(tc.path); got != tc.want {
				t.Errorf("LevelOf(%q) = %d, want %d", tc.path, got, tc.want)
			}
		})
	}
}

func TestPolicyFileNeverBelowRules(t *testing.T) {
	// The file names nothing above internal, but a rule covers .hum/ at
	// restricted: the rule wins (never below what the rules give).
	s := mustCompile(t, []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
		{Prefix: "/r/.hum/", Level: lv(restricted)},
	}}})
	if got := s.LevelOf("/r/.hum/policy.yaml"); got != restricted {
		t.Errorf("LevelOf = %d, want %d", got, restricted)
	}
	// A policy with no levels at all (agent rules only): file stays at the
	// normal level.
	s = mustCompile(t, []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
		{Prefix: "/r/x/", AgentRead: core.AgentDeny},
	}}})
	if got := s.LevelOf("/r/.hum/policy.yaml"); got != internal {
		t.Errorf("LevelOf = %d, want %d", got, internal)
	}
}

func TestAgentRule(t *testing.T) {
	s := mustCompile(t, teamNotes())
	for _, tc := range []struct {
		path   string
		want   core.AgentRead
		labels bool
	}{
		{"/tn/meetings/a", core.AgentLabels, true},
		{"/tn/meetings/public-notes/a", core.AgentAllow, false},
		{"/tn/meetings/q/a", core.AgentLabels, true}, // inherited
		{"/tn/drafts/a", core.AgentDeny, false},
		{"/tn/a", core.AgentAllow, false},
		{"/nowhere/a", core.AgentAllow, false},
	} {
		got, labels := s.AgentRule(tc.path)
		if got != tc.want || (labels != nil) != tc.labels {
			t.Errorf("AgentRule(%q) = %d, %v; want %d, labels=%v", tc.path, got, labels, tc.want, tc.labels)
		}
	}
}

func TestCompileErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ps     []core.HumPolicy
		reason string
		field  string
	}{
		{"child below parent rule", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
			{Prefix: "/r/a/", Level: lv(restricted)},
			{Prefix: "/r/a/b/", Level: lv(internal)},
		}}}, "below_parent_level", "rules[1].classification"},
		{"child below parent, listed first", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
			{Prefix: "/r/a/b/c/", Level: lv(public)},
			{Prefix: "/r/a/", Level: lv(restricted)},
		}}}, "below_parent_level", "rules[0].classification"},
		{"below grandparent through an inheriting rule", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
			{Prefix: "/r/a/", Level: lv(restricted)},
			{Prefix: "/r/a/b/", AgentRead: core.AgentDeny},
			{Prefix: "/r/a/b/c/", Level: lv(internal)},
		}}}, "below_parent_level", "rules[2].classification"},
		{"below repo default", []core.HumPolicy{{Repo: "r", Default: lv(restricted), Rules: []core.PolicyRule{
			{Prefix: "/r/a/", Level: lv(internal)},
		}}}, "below_parent_level", "rules[0].classification"},
		{"below deployment default when repo gives none", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
			{Prefix: "/r/a/", Level: lv(public)},
		}}}, "below_parent_level", "rules[0].classification"},
		{"unknown rule level", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
			{Prefix: "/r/a/", Level: lv(9)},
		}}}, "unknown_level", "rules[0].classification"},
		{"unknown repo level", []core.HumPolicy{{Repo: "r", Default: lv(9)}}, "unknown_level", "classification"},
		{"labels without labels", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
			{Prefix: "/r/a/", AgentRead: core.AgentLabels},
		}}}, "missing_labels", "rules[0].agent_read_labels"},
		{"unknown agent_read", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
			{Prefix: "/r/a/", AgentRead: 7},
		}}}, "bad_value", "rules[0].agent_read"},
		{"relative prefix", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{{Prefix: "r/a/"}}}}, "bad_value", "rules[0].prefix"},
		{"file prefix", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{{Prefix: "/r/a"}}}}, "bad_value", "rules[0].prefix"},
		{"dotdot prefix", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{{Prefix: "/r/../x/"}}}}, "bad_value", "rules[0].prefix"},
		{"prefix outside repo", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{{Prefix: "/s/a/"}}}}, "bad_value", "rules[0].prefix"},
		{"prefix shares repo name prefix", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{{Prefix: "/rr/a/"}}}}, "bad_value", "rules[0].prefix"},
		{"duplicate prefix", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{{Prefix: "/r/a/"}, {Prefix: "/r/a/"}}}}, "bad_value", "rules[1].prefix"},
		{"two policies for a repo", []core.HumPolicy{{Repo: "r"}, {Repo: "r"}}, "bad_value", ""},
		{"bad repo name", []core.HumPolicy{{Repo: "a/b"}}, "bad_value", ""},
		{"empty repo name", []core.HumPolicy{{Repo: ""}}, "bad_value", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Compile(testLevels(), 1, tc.ps)
			var ce *core.Error
			if !errors.As(err, &ce) {
				t.Fatalf("err = %v, want *core.Error", err)
			}
			if ce.Code != apierr.InvalidArgument {
				t.Errorf("code = %s", ce.Code)
			}
			d, ok := ce.Details.(*core.ConfigInvalidDetails)
			if !ok {
				t.Fatalf("details = %T", ce.Details)
			}
			if d.Reason != tc.reason || d.Field != tc.field || d.Line != 1 || !strings.HasSuffix(d.File, "/.hum/policy.yaml") {
				t.Errorf("details = %+v, want reason %s field %q", d, tc.reason, tc.field)
			}
		})
	}
}

func TestCompileAccepts(t *testing.T) {
	for _, tc := range []struct {
		name string
		ps   []core.HumPolicy
	}{
		{"empty", nil},
		{"child equal to parent", []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
			{Prefix: "/r/a/", Level: lv(restricted)}, {Prefix: "/r/a/b/", Level: lv(restricted)},
		}}}},
		{"rule at repo root above default", []core.HumPolicy{{Repo: "r", Default: lv(public), Rules: []core.PolicyRule{
			{Prefix: "/r/", Level: lv(internal)},
		}}}},
		{"public repo default below deployment default", []core.HumPolicy{{Repo: "r", Default: lv(public)}}},
		{"siblings at different levels", []core.HumPolicy{{Repo: "r", Default: lv(public), Rules: []core.PolicyRule{
			{Prefix: "/r/a/", Level: lv(restricted)}, {Prefix: "/r/b/", Level: lv(public)},
		}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Compile(testLevels(), 1, tc.ps); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCompileCopiesLabels(t *testing.T) {
	labels := map[string]string{"account": "compliant"}
	s := mustCompile(t, []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
		{Prefix: "/r/a/", AgentRead: core.AgentLabels, AgentLabels: labels},
	}}})
	labels["account"] = "changed"
	if _, got := s.AgentRule("/r/a/x"); got["account"] != "compliant" {
		t.Errorf("snapshot shares the caller's map: %v", got)
	}
}

// Keys used by the decision tests.
var (
	person1   = core.Caller{KeyID: "k_p1", Kind: core.KeyPerson, Paths: []string{"/tn/"}, MaxLevel: internal}
	person2   = core.Caller{KeyID: "k_p2", Kind: core.KeyPerson, Paths: []string{"/tn/"}, MaxLevel: restricted}
	person3   = core.Caller{KeyID: "k_p3", Kind: core.KeyPerson, Paths: []string{"/"}, MaxLevel: secret}
	docsOnly  = core.Caller{KeyID: "k_docs", Kind: core.KeyPerson, Paths: []string{"/tn/docs/"}, MaxLevel: secret}
	service2  = core.Caller{KeyID: "k_svc", Kind: core.KeyService, Paths: []string{"/tn/"}, MaxLevel: restricted}
	admin1    = core.Caller{KeyID: "k_adm", Kind: core.KeyPerson, Paths: []string{"/"}, Ops: []core.Op{core.OpAdmin}, MaxLevel: internal}
	agent2    = core.Caller{KeyID: "k_a2", Kind: core.KeySession, Paths: []string{"/tn/"}, MaxLevel: restricted}
	agent2lab = core.Caller{KeyID: "k_a2l", Kind: core.KeySession, Paths: []string{"/tn/"}, MaxLevel: restricted,
		Labels: map[string]string{"account": "compliant", "team": "x"}}
	agent2bad = core.Caller{KeyID: "k_a2b", Kind: core.KeySession, Paths: []string{"/tn/"}, MaxLevel: restricted,
		Labels: map[string]string{"account": "personal"}}
	agent3 = core.Caller{KeyID: "k_a3", Kind: core.KeySession, Paths: []string{"/tn/"}, MaxLevel: secret}
)

type want struct {
	ok      bool
	reason  core.DenyReason
	conceal bool
	level   core.Level
}

func check(t *testing.T, what string, got core.Decision, need core.Op, w want) {
	t.Helper()
	if got.OK != w.ok || got.Reason != w.reason || got.Conceal != w.conceal || got.PathLevel != w.level || got.Need != need {
		t.Errorf("%s = %+v, want OK=%v Reason=%d Conceal=%v PathLevel=%d Need=%s",
			what, got, w.ok, w.reason, w.conceal, w.level, need)
	}
}

func TestCanRead(t *testing.T) {
	s := mustCompile(t, teamNotes())
	lc := testLevels()
	for _, tc := range []struct {
		name string
		c    core.Caller
		path string
		want want
	}{
		{"allowed", person1, "/tn/readme.md", want{ok: true, level: internal}},
		{"paths do not cover: 403 even on a concealed level", docsOnly, "/tn/meetings/a.md", want{reason: core.DenyPaths, level: restricted}},
		{"paths do not cover: 403 on a normal level", docsOnly, "/tn/readme.md", want{reason: core.DenyPaths, level: internal}},
		{"paths do not cover a sibling repo", person2, "/tnx/a", want{reason: core.DenyPaths, level: internal}},
		{"level too low on concealed level: conceal", person1, "/tn/meetings/a.md", want{reason: core.DenyLevel, conceal: true, level: restricted}},
		{"level too low on non-concealed level: 403", person2, "/tn/vault/a", want{reason: core.DenyLevel, level: secret}},
		{"level enough", person2, "/tn/meetings/a.md", want{ok: true, level: restricted}},
		{"admin does not bypass level", admin1, "/tn/meetings/a.md", want{reason: core.DenyLevel, conceal: true, level: restricted}},
		{"service key skips agent condition", service2, "/tn/drafts/a", want{ok: true, level: internal}},
		{"person key skips agent labels", person2, "/tn/meetings/a.md", want{ok: true, level: restricted}},
		{"agent deny on non-concealed level: 403", agent2, "/tn/drafts/a", want{reason: core.DenyAgent, level: internal}},
		{"agent labels missing on concealed level: conceal", agent2, "/tn/meetings/a.md", want{reason: core.DenyAgent, conceal: true, level: restricted}},
		{"agent labels wrong value: conceal", agent2bad, "/tn/meetings/a.md", want{reason: core.DenyAgent, conceal: true, level: restricted}},
		{"agent labels superset passes", agent2lab, "/tn/meetings/a.md", want{ok: true, level: restricted}},
		{"agent allow under labels rule", agent2, "/tn/meetings/public-notes/a.md", want{ok: true, level: restricted}},
		{"agent inherits labels when rule gives none", agent2, "/tn/meetings/q/a", want{reason: core.DenyAgent, conceal: true, level: restricted}},
		{"level checked before agent", agent2, "/tn/vault/a", want{reason: core.DenyLevel, level: secret}},
		{"agent allowed on secret", agent3, "/tn/vault/inner/a", want{ok: true, level: secret}},
		{"policy file hidden from low key", person1, "/tn/.hum/policy.yaml", want{reason: core.DenyLevel, level: secret}},
		{"policy file hidden from restricted key", person2, "/tn/.hum/merge.yaml", want{reason: core.DenyLevel, level: secret}},
		{"policy file readable at top level", person3, "/tn/.hum/policy.yaml", want{ok: true, level: secret}},
		{"directory path equal to rule prefix", person1, "/tn/meetings/", want{reason: core.DenyLevel, conceal: true, level: restricted}},
		{"name without slash is judged as the directory too (B1)", person1, "/tn/meetings", want{reason: core.DenyLevel, conceal: true, level: restricted}},
		{"case differs: other path", person1, "/tn/MEETINGS/a", want{ok: true, level: internal}},
		{"dotdot never covered, level fails closed", person3, "/tn/docs/../meetings/a", want{reason: core.DenyPaths, level: secret}},
		{"single-file key", core.Caller{Kind: core.KeyPerson, Paths: []string{"/tn/meetings/a.md"}, MaxLevel: restricted},
			"/tn/meetings/a.md", want{ok: true, level: restricted}},
		{"zero-value key", core.Caller{}, "/pub/x", want{reason: core.DenyPaths, level: public}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, "CanRead("+tc.path+")", CanRead(tc.c, s, lc, tc.path), core.OpRead, tc.want)
		})
	}
}

func TestCanWrite(t *testing.T) {
	s := mustCompile(t, teamNotes())
	lc := testLevels()
	for _, tc := range []struct {
		name string
		c    core.Caller
		path string
		want want
	}{
		{"allowed", person1, "/tn/readme.md", want{ok: true, level: internal}},
		{"paths do not cover", docsOnly, "/tn/readme.md", want{reason: core.DenyPaths, level: internal}},
		{"level on concealed level: never conceal", person1, "/tn/meetings/a", want{reason: core.DenyLevel, level: restricted}},
		{"level on non-concealed level", person2, "/tn/vault/a", want{reason: core.DenyLevel, level: secret}},
		{"agent deny refuses write", agent2, "/tn/drafts/a", want{reason: core.DenyAgent, level: internal}},
		{"agent labels missing refuses write, no conceal", agent2, "/tn/meetings/a", want{reason: core.DenyAgent, level: restricted}},
		{"agent labels present", agent2lab, "/tn/meetings/a", want{ok: true, level: restricted}},
		{"person ignores agent rule", person2, "/tn/drafts/a", want{ok: true, level: internal}},
		{"policy file needs top level", person2, "/tn/.hum/policy.yaml", want{reason: core.DenyLevel, level: secret}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, "CanWrite("+tc.path+")", CanWrite(tc.c, s, lc, tc.path), core.OpWrite, tc.want)
		})
	}
}

func TestCanReadDir(t *testing.T) {
	s := mustCompile(t, teamNotes())
	lc := testLevels()
	meetingsOnly := core.Caller{Kind: core.KeyPerson, Paths: []string{"/tn/meetings/"}, MaxLevel: restricted}
	agentNotes := core.Caller{Kind: core.KeySession, Paths: []string{"/tn/meetings/public-notes/"}, MaxLevel: restricted}
	agentNotesLow := core.Caller{Kind: core.KeySession, Paths: []string{"/tn/meetings/public-notes/"}, MaxLevel: internal}
	agentFile := core.Caller{Kind: core.KeySession, Paths: []string{"/tn/drafts/a.md"}, MaxLevel: internal}
	for _, tc := range []struct {
		name string
		c    core.Caller
		dir  string
		want want
	}{
		{"covered and readable", person1, "/tn/", want{ok: true, level: internal}},
		{"without trailing slash", person1, "/tn", want{ok: true, level: internal}},
		{"concealed subdir left out", person1, "/tn/meetings/", want{reason: core.DenyLevel, conceal: true, level: restricted}},
		{"non-concealed subdir denied with levels", person2, "/tn/vault/", want{reason: core.DenyLevel, level: secret}},
		{"concealed subdir visible with level", person2, "/tn/meetings", want{ok: true, level: restricted}},
		{"parent of a key prefix is visible", meetingsOnly, "/tn/", want{ok: true, level: internal}},
		{"root is visible to a narrow key", meetingsOnly, "/", want{ok: true, level: internal}},
		{"parent of a key prefix the key cannot read is not", core.Caller{Kind: core.KeyPerson, Paths: []string{"/tn/meetings/"}, MaxLevel: internal},
			"/tn/", want{reason: core.DenyPaths, level: internal}},
		{"outside paths: 403", docsOnly, "/tn/meetings/", want{reason: core.DenyPaths, level: restricted}},
		{"sibling of key prefix not visible", docsOnly, "/tn/drafts/", want{reason: core.DenyPaths, level: internal}},
		{"agent: labels dir visible through allow rule below", agent2, "/tn/meetings/", want{ok: true, level: restricted}},
		{"agent: labels dir with no allow below hidden", agent2, "/tn/meetings/q/", want{reason: core.DenyAgent, conceal: true, level: restricted}},
		{"agent: deny dir on non-concealed level", agent2, "/tn/drafts/", want{reason: core.DenyAgent, level: internal}},
		{"agent: key prefix under denied dir", agentNotes, "/tn/meetings/", want{ok: true, level: restricted}},
		{"agent: key prefix too high for key", agentNotesLow, "/tn/", want{reason: core.DenyPaths, level: internal}},
		{"agent: file key under deny dir", agentFile, "/tn/drafts/", want{reason: core.DenyPaths, level: internal}},
		{"person: rules below do not open a dir outside paths", core.Caller{Kind: core.KeyPerson, Paths: []string{"/tn/drafts/"}, MaxLevel: restricted},
			"/tn/meetings/", want{reason: core.DenyPaths, level: restricted}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, "CanReadDir("+tc.dir+")", CanReadDir(tc.c, s, lc, tc.dir), core.OpRead, tc.want)
		})
	}
}

// A level the config does not know is treated as concealed (fail closed).
// Compile refuses such a config (TestCompileUnknownDefault), so the case
// is reached through a foreign snapshot.
func TestUnknownLevelConceals(t *testing.T) {
	lc := core.LevelConfig{Levels: []core.LevelDef{{ID: 0}, {ID: 1}}, Default: 1}
	d := CanRead(person1, fakeSnap{level: 5, agent: core.AgentAllow}, lc, "/tn/x")
	if d.OK || d.Reason != core.DenyLevel || !d.Conceal {
		t.Errorf("CanRead = %+v", d)
	}
}

// Another PolicySnapshot implementation still gets the paths, level and
// agent checks; only the rule-prefix walk of CanReadDir needs this
// package's snapshot.
type fakeSnap struct {
	level core.Level
	agent core.AgentRead
}

func (f fakeSnap) LevelOf(string) core.Level                            { return f.level }
func (f fakeSnap) AgentRule(string) (core.AgentRead, map[string]string) { return f.agent, nil }
func (f fakeSnap) Version() int64                                       { return 0 }

func TestForeignSnapshot(t *testing.T) {
	lc := testLevels()
	check(t, "deny", CanRead(agent2, fakeSnap{internal, core.AgentDeny}, lc, "/tn/a"), core.OpRead, want{reason: core.DenyAgent, level: internal})
	check(t, "labels with none required", CanRead(agent2, fakeSnap{internal, core.AgentLabels}, lc, "/tn/a"), core.OpRead, want{reason: core.DenyAgent, level: internal})
	check(t, "unknown agent value", CanRead(agent2, fakeSnap{internal, 9}, lc, "/tn/a"), core.OpRead, want{reason: core.DenyAgent, level: internal})
	check(t, "allow", CanReadDir(agent2, fakeSnap{internal, core.AgentAllow}, lc, "/tn/a/"), core.OpRead, want{ok: true, level: internal})
}

// benchPolicy builds n distinct nested rules in one repo, 1 to 8 segments
// deep with fan-out 4 per level, levels non-decreasing with depth (so many
// rules have rule parents and Compile checks them). deepest is one of the
// 8-deep prefixes.
func benchPolicy(n int) (ps []core.HumPolicy, deepest string) {
	p := core.HumPolicy{Repo: "big", Default: lv(public)}
	seen := map[string]bool{}
	for i := 0; len(p.Rules) < n; i++ {
		depth := i%8 + 1
		prefix, x := "/big/", i/8
		for d := 0; d < depth; d++ {
			prefix += fmt.Sprintf("d%d-%d/", d, x%4)
			x /= 4
		}
		if seen[prefix] {
			continue
		}
		seen[prefix] = true
		l := core.Level(depth / 3)
		p.Rules = append(p.Rules, core.PolicyRule{Prefix: prefix, Level: &l, AgentRead: core.AgentAllow})
		if depth == 8 {
			deepest = prefix
		}
	}
	return []core.HumPolicy{p}, deepest
}

func TestBenchPolicyCompiles(t *testing.T) {
	ps, deepest := benchPolicy(1000)
	s := mustCompile(t, ps)
	if len(ps[0].Rules) != 1000 || deepest == "" || s.LevelOf(deepest+"x") != 2 {
		t.Fatalf("rules=%d deepest=%q level=%d", len(ps[0].Rules), deepest, s.LevelOf(deepest+"x"))
	}
}

func BenchmarkCompile1000(b *testing.B) {
	ps, _ := benchPolicy(1000)
	lc := testLevels()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Compile(lc, 1, ps); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCanRead1000RulesDeepPath(b *testing.B) {
	ps, deepest := benchPolicy(1000)
	s := mustCompile(b, ps)
	lc := testLevels()
	c := core.Caller{Kind: core.KeySession, Paths: []string{"/big/"}, MaxLevel: secret}
	// 31 segments: the repo, 8 matching rules, 22 below the deepest rule.
	path := strings.TrimSuffix(deepest, "/")
	for i := 0; i < 22; i++ {
		path += fmt.Sprintf("/sub%d", i)
	}
	path += "/file.md"
	if d := CanRead(c, s, lc, path); !d.OK {
		b.Fatalf("setup: %+v for %s", d, path)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		CanRead(c, s, lc, path)
	}
}

func BenchmarkCanReadDir1000Rules(b *testing.B) {
	ps, _ := benchPolicy(1000)
	s := mustCompile(b, ps)
	lc := testLevels()
	// Worst case: a session key that covers nothing under /big/, so
	// CanReadDir walks all 1000 rule prefixes below the directory.
	c := core.Caller{Kind: core.KeySession, Paths: []string{"/other/"}, MaxLevel: secret}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		CanReadDir(c, s, lc, "/big/")
	}
}
