package policy

import (
	"errors"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Fixes from the K-0 security review: B1 (a directory name without its
// trailing slash), B2 (AgentRead 0 inherits), unknown default levels and
// non-canonical paths.

// dirPolicy has rules whose prefixes share a name with files and siblings,
// including ones that sort between "/r/secret" and "/r/secret/" ('-' and
// '.' sort before '/').
func dirPolicy() []core.HumPolicy {
	return []core.HumPolicy{{Repo: "r", Default: lv(internal), Rules: []core.PolicyRule{
		{Prefix: "/r/secret/", Level: lv(restricted)},
		{Prefix: "/r/secret-a/", Level: lv(internal)},
		{Prefix: "/r/secret.d/", Level: lv(internal)},
		{Prefix: "/r/secret0/", Level: lv(internal)},
		{Prefix: "/r/vault/", Level: lv(secret)},
		{Prefix: "/r/drafts/", AgentRead: core.AgentDeny},
		{Prefix: "/r/lab/", AgentRead: core.AgentLabels, AgentLabels: map[string]string{"account": "compliant"}},
		{Prefix: "/r/m/", AgentRead: core.AgentLabels, AgentLabels: map[string]string{"account": "compliant"}},
		{Prefix: "/r/m/open/", AgentRead: core.AgentAllow},
	}}}
}

var (
	rLow      = core.Caller{KeyID: "k_rl", Kind: core.KeyPerson, Paths: []string{"/r/"}, MaxLevel: internal}
	rMid      = core.Caller{KeyID: "k_rm", Kind: core.KeyPerson, Paths: []string{"/r/"}, MaxLevel: restricted}
	rAgent    = core.Caller{KeyID: "k_ra", Kind: core.KeySession, Paths: []string{"/r/"}, MaxLevel: restricted}
	rAgentLab = core.Caller{KeyID: "k_ral", Kind: core.KeySession, Paths: []string{"/r/"}, MaxLevel: restricted,
		Labels: map[string]string{"account": "compliant"}}
)

func TestDirNameWithoutSlash(t *testing.T) {
	s := mustCompile(t, dirPolicy())
	lc := testLevels()
	for _, tc := range []struct {
		name  string
		c     core.Caller
		path  string
		read  want
		write want
	}{
		{"concealed dir: read concealed, write 403", rLow, "/r/secret",
			want{reason: core.DenyLevel, conceal: true, level: restricted}, want{reason: core.DenyLevel, level: restricted}},
		{"concealed dir with slash: unchanged", rLow, "/r/secret/",
			want{reason: core.DenyLevel, conceal: true, level: restricted}, want{reason: core.DenyLevel, level: restricted}},
		{"concealed dir: key with the level passes", rMid, "/r/secret",
			want{ok: true, level: restricted}, want{ok: true, level: restricted}},
		{"non-concealed dir: 403 with level", rMid, "/r/vault",
			want{reason: core.DenyLevel, level: secret}, want{reason: core.DenyLevel, level: secret}},
		{"file next to dir unaffected", rLow, "/r/secret.md",
			want{ok: true, level: internal}, want{ok: true, level: internal}},
		{"sibling sharing the name unaffected", rLow, "/r/secretx",
			want{ok: true, level: internal}, want{ok: true, level: internal}},
		{"file in sibling dir unaffected", rLow, "/r/secretx/a",
			want{ok: true, level: internal}, want{ok: true, level: internal}},
		{"sibling sorting before the slash unaffected", rLow, "/r/secret-a",
			want{ok: true, level: internal}, want{ok: true, level: internal}},
		{"sibling with dot unaffected", rLow, "/r/secret.d",
			want{ok: true, level: internal}, want{ok: true, level: internal}},
		{"shorter name unaffected", rLow, "/r/secre",
			want{ok: true, level: internal}, want{ok: true, level: internal}},
		{"agent deny dir without slash", rAgent, "/r/drafts",
			want{reason: core.DenyAgent, level: internal}, want{reason: core.DenyAgent, level: internal}},
		{"agent: file next to deny dir unaffected", rAgent, "/r/drafts.md",
			want{ok: true, level: internal}, want{ok: true, level: internal}},
		{"agent labels dir without slash, no labels", rAgent, "/r/lab",
			want{reason: core.DenyAgent, level: internal}, want{reason: core.DenyAgent, level: internal}},
		{"agent labels dir without slash, labels match", rAgentLab, "/r/lab",
			want{ok: true, level: internal}, want{ok: true, level: internal}},
		// /r/m/open/ allows, but the name /r/m/open is also a file under the
		// labels rule /r/m/: the stricter of the two applies.
		{"agent: allow dir under labels rule takes the stricter", rAgent, "/r/m/open",
			want{reason: core.DenyAgent, level: internal}, want{reason: core.DenyAgent, level: internal}},
		{"agent: allow dir under labels rule, labels match", rAgentLab, "/r/m/open",
			want{ok: true, level: internal}, want{ok: true, level: internal}},
		{"person ignores agent rule on dir name", rLow, "/r/drafts",
			want{ok: true, level: internal}, want{ok: true, level: internal}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, "CanRead("+tc.path+")", CanRead(tc.c, s, lc, tc.path), core.OpRead, tc.read)
			check(t, "CanWrite("+tc.path+")", CanWrite(tc.c, s, lc, tc.path), core.OpWrite, tc.write)
		})
	}
	// LevelOf itself answers for the path as given.
	if got := s.LevelOf("/r/secret"); got != internal {
		t.Errorf("LevelOf(/r/secret) = %d, want %d", got, internal)
	}
}

// mapSnap is a foreign snapshot answering per exact path.
type mapSnap struct {
	levels map[string]core.Level
	agents map[string]core.AgentRead
}

func (m mapSnap) LevelOf(p string) core.Level {
	if l, ok := m.levels[p]; ok {
		return l
	}
	return internal
}

func (m mapSnap) AgentRule(p string) (core.AgentRead, map[string]string) {
	if a, ok := m.agents[p]; ok {
		return a, nil
	}
	return core.AgentAllow, nil
}

func (mapSnap) Version() int64 { return 0 }

func TestDirNameWithoutSlashForeignSnapshot(t *testing.T) {
	lc := testLevels()
	s := mapSnap{
		levels: map[string]core.Level{"/r/secret/": restricted},
		agents: map[string]core.AgentRead{"/r/drafts/": core.AgentDeny},
	}
	check(t, "read", CanRead(rLow, s, lc, "/r/secret"), core.OpRead, want{reason: core.DenyLevel, conceal: true, level: restricted})
	check(t, "write", CanWrite(rLow, s, lc, "/r/secret"), core.OpWrite, want{reason: core.DenyLevel, level: restricted})
	check(t, "agent", CanRead(rAgent, s, lc, "/r/drafts"), core.OpRead, want{reason: core.DenyAgent, level: internal})
	check(t, "file", CanRead(rLow, s, lc, "/r/secret.md"), core.OpRead, want{ok: true, level: internal})
}

// The extra directory lookup must not allocate on this package's snapshot.
func TestDirNameWithoutSlashNoAlloc(t *testing.T) {
	s := mustCompile(t, dirPolicy())
	lc := testLevels()
	for _, p := range []string{"/r/secret", "/r/secretx", "/r/a/very/long/path/that/is/over/thirty-two/bytes/x"} {
		if n := testing.AllocsPerRun(100, func() { CanRead(rAgentLab, s, lc, p) }); n != 0 {
			t.Errorf("CanRead(%s) allocates %v times", p, n)
		}
	}
}

func TestCmpWithSlash(t *testing.T) {
	for _, p := range []string{"", "/", "/r/", "/r/s", "/r/s/", "/r/s/x/", "/r/s-/", "/r/s./", "/r/s0/", "/r/t/", "/r/"} {
		for _, path := range []string{"/r/s", "/r", "/", "/r/s-", ""} {
			want := 0
			switch {
			case p < path+"/":
				want = -1
			case p > path+"/":
				want = 1
			}
			if got := cmpWithSlash(p, path); got != want {
				t.Errorf("cmpWithSlash(%q, %q) = %d, want %d", p, path, got, want)
			}
		}
	}
}

// B2: AgentRead 0 means "not given" and inherits; only an explicit
// AgentAllow relaxes the parent's deny.
func TestAgentReadZeroInherits(t *testing.T) {
	s := mustCompile(t, []core.HumPolicy{{Repo: "r", Rules: []core.PolicyRule{
		{Prefix: "/r/a/", AgentRead: core.AgentDeny},
		{Prefix: "/r/a/b/", Level: lv(restricted)},         // classification only, AgentRead 0
		{Prefix: "/r/a/b/c/"},                              // nothing at all
		{Prefix: "/r/a/open/", AgentRead: core.AgentAllow}, // the only way to relax
		{Prefix: "/r/a/open/z/", Level: lv(restricted)},    // inherits the allow
		{Prefix: "/r/l/", AgentRead: core.AgentLabels, AgentLabels: map[string]string{"k": "v"}},
		{Prefix: "/r/l/b/", Level: lv(restricted)}, // inherits labels
	}}})
	lc := testLevels()
	for _, tc := range []struct {
		name string
		path string
		want want
	}{
		{"classification-only child of deny stays denied", "/r/a/b/x", want{reason: core.DenyAgent, conceal: true, level: restricted}},
		{"classification-only child dir stays denied", "/r/a/b/", want{reason: core.DenyAgent, conceal: true, level: restricted}},
		{"grandchild with nothing stays denied", "/r/a/b/c/x", want{reason: core.DenyAgent, conceal: true, level: restricted}},
		{"explicit allow relaxes", "/r/a/open/x", want{ok: true, level: internal}},
		{"child of explicit allow inherits allow", "/r/a/open/z/x", want{ok: true, level: restricted}},
		{"classification-only child of labels keeps labels", "/r/l/b/x", want{reason: core.DenyAgent, conceal: true, level: restricted}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, "CanRead("+tc.path+")", CanRead(rAgent, s, lc, tc.path), core.OpRead, tc.want)
		})
	}
	if a, _ := s.AgentRule("/r/a/b/x"); a != core.AgentDeny {
		t.Errorf("AgentRule(/r/a/b/x) = %d, want deny", a)
	}
	if a, l := s.AgentRule("/r/l/b/x"); a != core.AgentLabels || l["k"] != "v" {
		t.Errorf("AgentRule(/r/l/b/x) = %d %v, want labels", a, l)
	}
	// A person key is not held by the agent condition.
	check(t, "person", CanRead(rMid, s, lc, "/r/a/b/x"), core.OpRead, want{ok: true, level: restricted})
}

func TestCompileUnknownDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		lc   core.LevelConfig
	}{
		{"default not in levels", core.LevelConfig{Levels: []core.LevelDef{{ID: 0}, {ID: 1}}, Default: 5}},
		{"no levels at all", core.LevelConfig{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Compile(tc.lc, 1, nil)
			var ce *core.Error
			if !errors.As(err, &ce) || ce.Code != apierr.InvalidArgument {
				t.Fatalf("err = %v, want INVALID_ARGUMENT", err)
			}
			d, ok := ce.Details.(*core.ConfigInvalidDetails)
			if !ok || d.Reason != "unknown_level" || d.Field != "default" || d.File != "" {
				t.Errorf("details = %+v", ce.Details)
			}
		})
	}
	// A repo classification not in the levels is caught too (also in
	// TestCompileErrors), even when it equals no rule.
	_, err := Compile(testLevels(), 1, []core.HumPolicy{{Repo: "r", Default: lv(-1)}})
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Details.(*core.ConfigInvalidDetails).Reason != "unknown_level" {
		t.Errorf("repo default -1: err = %v", err)
	}
}

func TestNonCanonicalFailsClosed(t *testing.T) {
	s := mustCompile(t, []core.HumPolicy{{Repo: "r", Default: lv(public), Rules: []core.PolicyRule{
		{Prefix: "/r/pub/", AgentRead: core.AgentAllow},
		{Prefix: "/r/secret/", Level: lv(restricted), AgentRead: core.AgentDeny},
	}}})
	lc := testLevels()
	for _, p := range []string{
		"/r/pub/../secret/x",
		"/r/pub/./x",
		"/r//pub/x",
		"r/pub/x",
		"",
		`/r/pub\x`,
		"/r/pub/..",
		"/r/púb/x", // not NFC
	} {
		if got := s.LevelOf(p); got != secret {
			t.Errorf("LevelOf(%q) = %d, want the highest level %d", p, got, secret)
		}
		if a, l := s.AgentRule(p); a != core.AgentDeny || l != nil {
			t.Errorf("AgentRule(%q) = %d %v, want deny", p, a, l)
		}
		all := core.Caller{Kind: core.KeySession, Paths: []string{"/"}, MaxLevel: secret}
		if d := CanRead(all, s, lc, p); d.OK || d.PathLevel != secret {
			t.Errorf("CanRead(%q) = %+v, want denied at %d", p, d, secret)
		}
	}
	// Canonical paths still resolve normally.
	if got := s.LevelOf("/r/pub/x"); got != public {
		t.Errorf("LevelOf(/r/pub/x) = %d", got)
	}
	if a, _ := s.AgentRule("/r/pub/x"); a != core.AgentAllow {
		t.Errorf("AgentRule(/r/pub/x) = %d", a)
	}
}
