package pgcore

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

func lvl(l core.Level) *core.Level { return &l }

func policyDetails(t *testing.T, err error) *core.ConfigInvalidDetails {
	t.Helper()
	var ce *core.Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v (%T), want *core.Error", err, err)
	}
	if ce.Code != apierr.InvalidArgument {
		t.Fatalf("code = %s, want INVALID_ARGUMENT", ce.Code)
	}
	d, ok := ce.Details.(*core.ConfigInvalidDetails)
	if !ok {
		t.Fatalf("details = %T, want *core.ConfigInvalidDetails", ce.Details)
	}
	if !strings.Contains(ce.Message, d.File) {
		t.Errorf("message %q does not name the file", ce.Message)
	}
	return d
}

// The reasons docs/errors.md and api/openapi.yaml allow in ConfigInvalidDetails.
var configReasons = map[string]bool{
	"missing_keep": true, "below_minimum": true, "bad_pattern": true, "unknown_field": true,
	"bad_value": true, "syntax": true, "unknown_level": true, "below_parent_level": true, "missing_labels": true,
}

func TestPolicyParseOK(t *testing.T) {
	lc := core.DefaultLevelConfig()
	cases := []struct {
		name string
		in   string
		want core.HumPolicy
	}{
		{"empty", "", core.HumPolicy{Repo: "kb"}},
		{"comments only", "# nothing yet\n\n", core.HumPolicy{Repo: "kb"}},
		{"null document", "~\n", core.HumPolicy{Repo: "kb"}},
		{"empty mapping", "{}\n", core.HumPolicy{Repo: "kb"}},
		{"classification only", "classification: public\n", core.HumPolicy{Repo: "kb", Default: lvl(0)}},
		{"rules null", "rules:\n", core.HumPolicy{Repo: "kb"}},
		{"rules empty", "rules: []\n", core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{}}},
		{"proposal example", `classification: internal
rules:
  - prefix: /kb/meetings/
    classification: restricted
    agent_read: labels
    agent_read_labels: { account: compliant }
  - prefix: /kb/meetings/public-notes/
    agent_read: allow
`, core.HumPolicy{Repo: "kb", Default: lvl(1), Rules: []core.PolicyRule{
			{Prefix: "/kb/meetings/", Level: lvl(2), AgentRead: core.AgentLabels, AgentLabels: map[string]string{"account": "compliant"}},
			{Prefix: "/kb/meetings/public-notes/", AgentRead: core.AgentAllow},
		}}},
		{"agent_read omitted stays inherit", "rules:\n  - prefix: /kb/a/\n    classification: restricted\n",
			core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/a/", Level: lvl(2), AgentRead: core.AgentInherit}}}},
		{"deny", "rules:\n  - prefix: /kb/a/\n    agent_read: deny\n",
			core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/a/", AgentRead: core.AgentDeny}}}},
		{"rule at the repo root", "rules:\n  - prefix: /kb/\n    classification: restricted\n",
			core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/", Level: lvl(2)}}}},
		{"keys in any order", "rules:\n  - agent_read_labels: {a: b}\n    agent_read: labels\n    prefix: /kb/x/\nclassification: public\n",
			core.HumPolicy{Repo: "kb", Default: lvl(0), Rules: []core.PolicyRule{{Prefix: "/kb/x/", AgentRead: core.AgentLabels, AgentLabels: map[string]string{"a": "b"}}}}},
		{"child listed before parent", "rules:\n  - prefix: /kb/a/b/\n    classification: restricted\n  - prefix: /kb/a/\n    classification: internal\n",
			core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/a/b/", Level: lvl(2)}, {Prefix: "/kb/a/", Level: lvl(1)}}}},
		{"sibling prefixes are not parents", "rules:\n  - prefix: /kb/ab/\n    classification: restricted\n  - prefix: /kb/a/\n    classification: internal\n",
			core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/ab/", Level: lvl(2)}, {Prefix: "/kb/a/", Level: lvl(1)}}}},
		{"grandparent without level skipped", "classification: public\nrules:\n  - prefix: /kb/a/\n    agent_read: deny\n  - prefix: /kb/a/b/\n    classification: public\n",
			core.HumPolicy{Repo: "kb", Default: lvl(0), Rules: []core.PolicyRule{{Prefix: "/kb/a/", AgentRead: core.AgentDeny}, {Prefix: "/kb/a/b/", Level: lvl(0)}}}},
		{"equal to parent", "rules:\n  - prefix: /kb/a/\n    classification: restricted\n  - prefix: /kb/a/b/\n    classification: restricted\n",
			core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/a/", Level: lvl(2)}, {Prefix: "/kb/a/b/", Level: lvl(2)}}}},
		{"repo default below deployment default", "classification: public\nrules:\n  - prefix: /kb/p/\n    classification: public\n",
			core.HumPolicy{Repo: "kb", Default: lvl(0), Rules: []core.PolicyRule{{Prefix: "/kb/p/", Level: lvl(0)}}}},
		{"quoted strings", "classification: \"internal\"\nrules:\n  - prefix: '/kb/a b/'\n    agent_read: \"labels\"\n    agent_read_labels: {tier: \"1\", ok: \"true\"}\n",
			core.HumPolicy{Repo: "kb", Default: lvl(1), Rules: []core.PolicyRule{{Prefix: "/kb/a b/", AgentRead: core.AgentLabels, AgentLabels: map[string]string{"tier": "1", "ok": "true"}}}}},
		{"block labels", "rules:\n  - prefix: /kb/a/\n    agent_read: labels\n    agent_read_labels:\n      account: compliant\n      team: risk\n",
			core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/a/", AgentRead: core.AgentLabels, AgentLabels: map[string]string{"account": "compliant", "team": "risk"}}}}},
		{"rule with prefix only", "rules:\n  - prefix: /kb/a/\n", core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/a/"}}}},
		{"hum directory", "rules:\n  - prefix: /kb/.hum/\n    classification: restricted\n",
			core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/.hum/", Level: lvl(2)}}}},
		{"unicode NFC prefix", "rules:\n  - prefix: /kb/caf\u00e9/\n", core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/caf\u00e9/"}}}},
		{"BOM and CRLF", "\ufeffclassification: public\r\n", core.HumPolicy{Repo: "kb", Default: lvl(0)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := PolicyParser{}.Parse("/kb/", []byte(c.in), lc)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got  %#v\nwant %#v", got, c.want)
			}
			// Whatever the parser accepts, Compile accepts.
			if _, err := policy.Compile(lc, 1, []core.HumPolicy{got}); err != nil {
				t.Errorf("Compile rejected parsed policy: %v", err)
			}
		})
	}
}

func TestPolicyParseErrors(t *testing.T) {
	lc := core.DefaultLevelConfig()
	cases := []struct {
		name   string
		in     string
		line   int
		field  string
		reason string
	}{
		// syntax
		{"unclosed flow list", "rules:\n  - prefix: [/a/\n", 1, "", "syntax"},
		{"mapping value in scalar", "rules:\n  - prefix: /kb/a/\n    classification: a: b\n", 3, "", "syntax"},
		{"unterminated quote", "classification: public\nrules:\n  - prefix: \"/kb/a/\n", 3, "", "syntax"},
		{"bad indentation", "rules:\n  - prefix: /kb/a/\n      classification: public\n", 3, "", "syntax"},
		{"tab indentation", "rules:\n\t- prefix: /kb/a/\n", 2, "", "syntax"},
		{"top level list", "- prefix: /kb/a/\n", 1, "", "syntax"},
		{"top level scalar", "hello\n", 1, "", "syntax"},
		{"two documents", "classification: public\n---\nclassification: internal\n", 2, "", "syntax"},
		{"duplicate top key", "classification: public\nclassification: restricted\n", 2, "", "syntax"},
		{"duplicate rule key", "rules:\n  - prefix: /kb/a/\n    classification: public\n    classification: restricted\n", 4, "", "syntax"},
		{"duplicate label key", "rules:\n  - prefix: /kb/a/\n    agent_read: labels\n    agent_read_labels: {a: x, a: y}\n", 4, "", "syntax"},
		{"anchor and alias", "classification: &l internal\nrules:\n  - prefix: /kb/a/\n    classification: *l\n", 1, "", "syntax"},
		{"merge key with alias", "base: &b {agent_read: deny}\nrules:\n  - <<: *b\n    prefix: /kb/a/\n", 1, "", "syntax"},
		{"custom tag", "classification: !lvl internal\n", 1, "", "syntax"},
		{"non-scalar key", "rules:\n  - ? [a]\n    : b\n", 2, "", "syntax"},
		{"too large", "# " + strings.Repeat("x", MaxPolicySize) + "\n", 1, "", "syntax"},
		{"not utf-8", "classification: \xff\n", 1, "", "syntax"},

		// unknown_field
		{"unknown top key", "classification: public\nacl: []\n", 2, "acl", "unknown_field"},
		{"misspelt top key", "classifcation: public\n", 1, "classifcation", "unknown_field"},
		{"unknown rule key", "rules:\n  - prefix: /kb/a/\n    level: restricted\n", 3, "rules[0].level", "unknown_field"},
		{"read list not in v0.2", "rules:\n  - prefix: /kb/a/\n    read: [user:x]\n", 3, "rules[0].read", "unknown_field"},
		{"second rule unknown key", "rules:\n  - prefix: /kb/a/\n  - prefix: /kb/b/\n    agent: deny\n", 4, "rules[1].agent", "unknown_field"},
		{"merge key", "rules:\n  - <<: {agent_read: deny}\n    prefix: /kb/a/\n", 2, "rules[0].<<", "unknown_field"},

		// unknown_level
		{"unknown repo level", "classification: secret\n", 1, "classification", "unknown_level"},
		{"unknown rule level", "rules:\n  - prefix: /kb/a/\n    classification: Restricted\n", 3, "rules[0].classification", "unknown_level"},
		{"level by id", "classification: 2\n", 1, "classification", "bad_value"},
		{"level empty string", "classification: \"\"\n", 1, "classification", "bad_value"},
		{"level null", "classification:\n", 1, "classification", "bad_value"},
		{"level list", "rules:\n  - prefix: /kb/a/\n    classification: [internal]\n", 3, "rules[0].classification", "bad_value"},

		// below_parent_level
		{"below repo classification", "classification: restricted\nrules:\n  - prefix: /kb/a/\n    classification: internal\n", 4, "rules[0].classification", "below_parent_level"},
		{"below deployment default", "rules:\n  - prefix: /kb/a/\n    classification: public\n", 3, "rules[0].classification", "below_parent_level"},
		{"below parent rule", "rules:\n  - prefix: /kb/a/\n    classification: restricted\n  - prefix: /kb/a/b/\n    classification: internal\n", 5, "rules[1].classification", "below_parent_level"},
		{"child before parent", "rules:\n  - prefix: /kb/a/b/c/\n    classification: internal\n  - prefix: /kb/a/\n    classification: restricted\n", 3, "rules[0].classification", "below_parent_level"},
		{"below grandparent through rule without level", "rules:\n  - prefix: /kb/a/\n    classification: restricted\n  - prefix: /kb/a/b/\n    agent_read: allow\n  - prefix: /kb/a/b/c/\n    classification: internal\n", 7, "rules[2].classification", "below_parent_level"},
		{"root rule below repo classification", "classification: internal\nrules:\n  - prefix: /kb/\n    classification: public\n", 4, "rules[0].classification", "below_parent_level"},
		{"below root rule", "rules:\n  - prefix: /kb/\n    classification: restricted\n  - prefix: /kb/a/\n    classification: internal\n", 5, "rules[1].classification", "below_parent_level"},

		// missing_labels
		{"labels without labels", "rules:\n  - prefix: /kb/a/\n    agent_read: labels\n", 3, "rules[0].agent_read_labels", "missing_labels"},
		{"labels with empty labels", "rules:\n  - prefix: /kb/a/\n    agent_read: labels\n    agent_read_labels: {}\n", 3, "rules[0].agent_read_labels", "missing_labels"},

		// bad_value
		{"rules not a list", "rules: {prefix: /kb/a/}\n", 1, "rules", "bad_value"},
		{"rules scalar", "rules: none\n", 1, "rules", "bad_value"},
		{"rule not a mapping", "rules:\n  - /a/\n", 2, "rules[0]", "bad_value"},
		{"missing prefix", "rules:\n  - classification: restricted\n", 2, "rules[0].prefix", "bad_value"},
		{"relative prefix", "rules:\n  - prefix: meetings/\n", 2, "rules[0].prefix", "bad_value"},
		{"repo-relative prefix", "rules:\n  - prefix: kb/meetings/\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix in another repo", "rules:\n  - prefix: /other/a/\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix in a repo sharing the name start", "rules:\n  - prefix: /kbx/a/\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix above the repo", "rules:\n  - prefix: /\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix is the repo without slash", "rules:\n  - prefix: /kb\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix not a directory", "rules:\n  - prefix: /kb/meetings\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix is a file", "rules:\n  - prefix: /kb/a/notes.md\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix with dotdot", "rules:\n  - prefix: /kb/a/../b/\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix escaping repo", "rules:\n  - prefix: /kb/../other/\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix with dot", "rules:\n  - prefix: /kb/a/./b/\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix with empty segment", "rules:\n  - prefix: /kb/a//b/\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix with backslash", "rules:\n  - prefix: '/kb/a\\b/'\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix not NFC", "rules:\n  - prefix: /kb/cafe\u0301/\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix wildcard", "rules:\n  - prefix: /kb/topics/*/state/\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix empty", "rules:\n  - prefix: \"\"\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix number", "rules:\n  - prefix: 12\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix list", "rules:\n  - prefix: [/a/]\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix with newline", "rules:\n  - prefix: \"/kb/a\\nb/\"\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix with NUL", "rules:\n  - prefix: \"/kb/a\\0b/\"\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix with tab", "rules:\n  - prefix: \"/kb/a\\tb/\"\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix in .git", "rules:\n  - prefix: /kb/.git/\n", 2, "rules[0].prefix", "bad_value"},
		{"prefix segment too long", "rules:\n  - prefix: /kb/" + strings.Repeat("s", 256) + "/\n", 2, "rules[0].prefix", "bad_value"},
		{"classification tagged int", "classification: !!int 2\n", 1, "classification", "bad_value"},
		{"prefix tagged str number", "rules:\n  - prefix: !!str 12\n", 2, "rules[0].prefix", "bad_value"},
		{"duplicate prefix", "rules:\n  - prefix: /kb/a/\n    classification: restricted\n  - prefix: /kb/b/\n  - prefix: /kb/a/\n    agent_read: deny\n", 5, "rules[2].prefix", "bad_value"},
		{"duplicate root prefix", "rules:\n  - prefix: /kb/\n  - prefix: /kb/\n", 3, "rules[1].prefix", "bad_value"},
		{"unknown agent_read", "rules:\n  - prefix: /kb/a/\n    agent_read: maybe\n", 3, "rules[0].agent_read", "bad_value"},
		{"agent_read bool", "rules:\n  - prefix: /kb/a/\n    agent_read: true\n", 3, "rules[0].agent_read", "bad_value"},
		{"agent_read case", "rules:\n  - prefix: /kb/a/\n    agent_read: Deny\n", 3, "rules[0].agent_read", "bad_value"},
		{"labels without agent_read", "rules:\n  - prefix: /kb/a/\n    agent_read_labels: {a: b}\n", 3, "rules[0].agent_read_labels", "bad_value"},
		{"labels with deny", "rules:\n  - prefix: /kb/a/\n    agent_read: deny\n    agent_read_labels: {a: b}\n", 4, "rules[0].agent_read_labels", "bad_value"},
		{"labels not a mapping", "rules:\n  - prefix: /kb/a/\n    agent_read: labels\n    agent_read_labels: [a]\n", 4, "rules[0].agent_read_labels", "bad_value"},
		{"label value bool", "rules:\n  - prefix: /kb/a/\n    agent_read: labels\n    agent_read_labels: {ok: true}\n", 4, "rules[0].agent_read_labels.ok", "bad_value"},
		{"label value empty", "rules:\n  - prefix: /kb/a/\n    agent_read: labels\n    agent_read_labels:\n      ok:\n", 5, "rules[0].agent_read_labels.ok", "bad_value"},
		{"label value nested", "rules:\n  - prefix: /kb/a/\n    agent_read: labels\n    agent_read_labels: {ok: {x: y}}\n", 4, "rules[0].agent_read_labels.ok", "bad_value"},
		{"label name number", "rules:\n  - prefix: /kb/a/\n    agent_read: labels\n    agent_read_labels: {1: x}\n", 4, "rules[0].agent_read_labels", "bad_value"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := PolicyParser{}.Parse("/kb/", []byte(c.in), lc)
			if err == nil {
				t.Fatal("Parse accepted the file")
			}
			d := policyDetails(t, err)
			if d.File != "/kb/.hum/policy.yaml" || d.Line != c.line || d.Field != c.field || d.Reason != c.reason {
				t.Errorf("details = %+v, want line %d field %q reason %q (err %v)", *d, c.line, c.field, c.reason, err)
			}
			if !configReasons[d.Reason] {
				t.Errorf("reason %q is not in the documented ConfigInvalidDetails enum", d.Reason)
			}
		})
	}
}

// The error a file gets does not depend on map iteration or retries: the
// same input always produces the same details and message.
func TestPolicyParseStableErrors(t *testing.T) {
	lc := core.DefaultLevelConfig()
	in := []byte("rules:\n  - prefix: /kb/a/\n    classification: restricted\n  - prefix: /kb/a/b/\n    classification: public\n  - prefix: /kb/a/c/\n    classification: internal\n")
	_, first := PolicyParser{}.Parse("/kb/", in, lc)
	for i := 0; i < 20; i++ {
		_, err := PolicyParser{}.Parse("/kb/", in, lc)
		if err.Error() != first.Error() || !reflect.DeepEqual(policyDetails(t, err), policyDetails(t, first)) {
			t.Fatalf("run %d: %v, first %v", i, err, first)
		}
	}
	if d := policyDetails(t, first); d.Line != 5 || d.Field != "rules[1].classification" {
		t.Errorf("first offender in file order: %+v", *d)
	}
}

func TestPolicyParseRepoName(t *testing.T) {
	lc := core.DefaultLevelConfig()
	in := []byte("rules:\n  - prefix: /kb/a/\n")
	for _, repo := range []string{"/kb/", "kb", "/kb", "kb/"} {
		got, err := PolicyParser{}.Parse(repo, in, lc)
		if err != nil {
			t.Fatalf("%q: %v", repo, err)
		}
		if got.Repo != "kb" || got.Rules[0].Prefix != "/kb/a/" {
			t.Errorf("%q: %+v", repo, got)
		}
	}
	for _, repo := range []string{"", "/", "/a/b/", "/../", "/./"} {
		_, err := PolicyParser{}.Parse(repo, in, lc)
		if d := policyDetails(t, err); d.Reason != "bad_value" || d.Field != "" || d.Line != 1 {
			t.Errorf("%q: %+v", repo, *d)
		}
	}
}

// Level names come from the deployment config: renamed and added levels
// are picked up, ids are what the policy carries.
func TestPolicyParseCustomLevels(t *testing.T) {
	lc := core.LevelConfig{
		Levels: []core.LevelDef{
			{ID: 0, Name: "open"},
			{ID: 3, Name: "team"},
			{ID: 7, Name: "board", Conceal: true},
		},
		Default:    3,
		KeyDefault: 3,
	}
	got, err := PolicyParser{}.Parse("/kb/", []byte("rules:\n  - prefix: /kb/minutes/\n    classification: board\n  - prefix: /kb/pub/\n    classification: team\n"), lc)
	if err != nil {
		t.Fatal(err)
	}
	want := []core.PolicyRule{{Prefix: "/kb/minutes/", Level: lvl(7)}, {Prefix: "/kb/pub/", Level: lvl(3)}}
	if !reflect.DeepEqual(got.Rules, want) {
		t.Errorf("rules = %#v", got.Rules)
	}
	// The default-config names are unknown here.
	_, err = PolicyParser{}.Parse("/kb/", []byte("classification: internal\n"), lc)
	if d := policyDetails(t, err); d.Reason != "unknown_level" || !strings.Contains(err.Error(), "open, team, board") {
		t.Errorf("err %v details %+v", err, *d)
	}
	// below the deployment default (team = 3)
	_, err = PolicyParser{}.Parse("/kb/", []byte("rules:\n  - prefix: /kb/x/\n    classification: open\n"), lc)
	if d := policyDetails(t, err); d.Reason != "below_parent_level" || d.Line != 3 {
		t.Errorf("details %+v", *d)
	}
}

// Parsed policies compile into a snapshot that answers what the file says.
func TestPolicyParseRoundTripCompile(t *testing.T) {
	lc := core.DefaultLevelConfig()
	kb, err := PolicyParser{}.Parse("/kb/", []byte(`classification: internal
rules:
  - prefix: /kb/meetings/
    classification: restricted
    agent_read: labels
    agent_read_labels: { account: compliant }
  - prefix: /kb/meetings/public-notes/
    agent_read: allow
  - prefix: /kb/meetings/board/
    agent_read: deny
  - prefix: /kb/meetings/board/drafts/
    classification: restricted
`), lc)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := PolicyParser{}.Parse("/site/", []byte("classification: public\n"), lc)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := policy.Compile(lc, 42, []core.HumPolicy{kb, pub})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Version() != 42 {
		t.Errorf("version %d", snap.Version())
	}
	levels := map[string]core.Level{
		"/kb/readme.md":                  1,
		"/kb/meetings/a.md":              2,
		"/kb/meetings/public-notes/x.md": 2, // level inherited
		"/kb/meetings/board/drafts/d.md": 2,
		"/kb/meetingsx/a.md":             1,
		"/site/index.html":               0,
		"/other/a.md":                    1, // no policy: deployment default
		"/kb/.hum/policy.yaml":           2, // highest level the file names (D43 Q2)
		"/kb/.hum/merge.yaml":            2,
		"/site/.hum/policy.yaml":         0,
	}
	for p, want := range levels {
		if got := snap.LevelOf(p); got != want {
			t.Errorf("LevelOf(%s) = %d, want %d", p, got, want)
		}
	}
	agents := []struct {
		path   string
		read   core.AgentRead
		labels map[string]string
	}{
		{"/kb/readme.md", core.AgentAllow, nil},
		{"/kb/meetings/a.md", core.AgentLabels, map[string]string{"account": "compliant"}},
		{"/kb/meetings/public-notes/x.md", core.AgentAllow, nil},
		{"/kb/meetings/board/x.md", core.AgentDeny, nil},
		// drafts/ sets only a level: agent_read stays inherited (deny), not allow.
		{"/kb/meetings/board/drafts/d.md", core.AgentDeny, nil},
	}
	for _, a := range agents {
		r, l := snap.AgentRule(a.path)
		if r != a.read || !reflect.DeepEqual(l, a.labels) {
			t.Errorf("AgentRule(%s) = %d %v, want %d %v", a.path, r, l, a.read, a.labels)
		}
	}

	// Decisions on top of the parsed policy.
	session := core.Caller{KeyID: "k", Kind: core.KeySession, Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpWrite},
		MaxLevel: 2, AgentSession: "s1", Labels: map[string]string{"account": "compliant"}}
	if d := policy.CanRead(session, snap, lc, "/kb/meetings/a.md"); !d.OK {
		t.Errorf("labelled session key denied: %+v", d)
	}
	if d := policy.CanRead(session, snap, lc, "/kb/meetings/board/x.md"); d.OK || d.Reason != core.DenyAgent {
		t.Errorf("deny rule allowed: %+v", d)
	}
	low := core.Caller{KeyID: "l", Paths: []string{"/"}, Ops: []core.Op{core.OpRead}, MaxLevel: 1}
	if d := policy.CanRead(low, snap, lc, "/kb/meetings/a.md"); d.OK || d.Reason != core.DenyLevel || !d.Conceal {
		t.Errorf("internal key on restricted path: %+v", d)
	}
	if d := policy.CanRead(low, snap, lc, "/kb/.hum/policy.yaml"); d.OK || !d.Conceal {
		t.Errorf("internal key read the policy file: %+v", d)
	}
}

// Parse catches everything Compile would reject, with the same reason and
// field but the real line, so the merge precheck never reaches Compile with
// a policy Compile refuses.
func TestPolicyParseAgreesWithCompile(t *testing.T) {
	lc := core.DefaultLevelConfig()
	cases := []string{
		"rules:\n  - prefix: /kb/a/\n    classification: restricted\n  - prefix: /kb/a/b/\n    classification: internal\n",
		"classification: restricted\nrules:\n  - prefix: /kb/x/\n    classification: public\n",
		"rules:\n  - prefix: /kb/a/\n  - prefix: /kb/a/\n",
		"rules:\n  - prefix: /kb/a/\n    agent_read: labels\n",
	}
	for _, in := range cases {
		_, perr := PolicyParser{}.Parse("/kb/", []byte(in), lc)
		pd := policyDetails(t, perr)
		// Build what a lenient parser would have produced and compile it.
		var h core.HumPolicy
		switch pd.Reason {
		case "below_parent_level":
			if strings.HasPrefix(in, "classification") {
				h = core.HumPolicy{Repo: "kb", Default: lvl(2), Rules: []core.PolicyRule{{Prefix: "/kb/x/", Level: lvl(0)}}}
			} else {
				h = core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/a/", Level: lvl(2)}, {Prefix: "/kb/a/b/", Level: lvl(1)}}}
			}
		case "bad_value":
			h = core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/a/"}, {Prefix: "/kb/a/"}}}
		case "missing_labels":
			h = core.HumPolicy{Repo: "kb", Rules: []core.PolicyRule{{Prefix: "/kb/a/", AgentRead: core.AgentLabels}}}
		}
		_, cerr := policy.Compile(lc, 1, []core.HumPolicy{h})
		cd := policyDetails(t, cerr)
		if cd.Reason != pd.Reason || cd.Field != pd.Field || cd.File != pd.File {
			t.Errorf("%q: parse %+v, compile %+v", in, *pd, *cd)
		}
	}
}
