package merge

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// The two examples from design 7.5 and 6.13, written out as files.
const humRepoConfig = `# /hum/.hum/merge.yaml
rules:
  - paths: ["CHANGELOG.md", "docs/decisions/log.md"]
    strategy: append            # both sides only appended at the end
  - paths: ["go.sum"]
    strategy: regenerate        # never auto-merge
    command: "go mod tidy"
  - paths: ["api/openapi.yaml", "migrations/**"]
    strategy: text
    allow_auto_merge: false     # any auto-merge here goes back to review
  - paths: ["**/*.png", "**/*.zip"]
    strategy: none              # both changed = conflict
  - paths: ["**/*"]
    strategy: text
`

const kbRepoConfig = `# /kb/.hum/merge.yaml   (example; paths are made up)
rules:
  - paths: ["**/timeline.md", "**/chat-digest.md"]
    strategy: append            # bots only add lines at the end
  - paths: ["topics/*/owners.json"]
    strategy: json
    array_keys: { scopes: id }
  - paths: ["**/*"]
    strategy: text

retention:
  - paths: ["topics/*/state/**"]
    keep_versions: 20           # keep the latest 20 versions of each file
    keep_days: 7                # and every version replaced in the last 7 days
  - paths: ["topics/*/owners.json"]
    keep_versions: 5
  # export: skip               # the default
  # not listed = keep every version
`

func TestParseDesignExamples(t *testing.T) {
	c, err := ParseConfig("/hum/", []byte(humRepoConfig))
	if err != nil {
		t.Fatal(err)
	}
	want := []core.MergeRule{
		{Pattern: "CHANGELOG.md", Strategy: core.StrategyAppend, AllowAutoMerge: true},
		{Pattern: "docs/decisions/log.md", Strategy: core.StrategyAppend, AllowAutoMerge: true},
		{Pattern: "go.sum", Strategy: core.StrategyRegenerate, AllowAutoMerge: true},
		{Pattern: "api/openapi.yaml", Strategy: core.StrategyText, AllowAutoMerge: true},
		{Pattern: "migrations/**", Strategy: core.StrategyText, AllowAutoMerge: true},
		{Pattern: "**/*.png", Strategy: core.StrategyNone, AllowAutoMerge: true},
		{Pattern: "**/*.zip", Strategy: core.StrategyNone, AllowAutoMerge: true},
		{Pattern: "**/*", Strategy: core.StrategyText, AllowAutoMerge: true},
	}
	if !reflect.DeepEqual(c.MergeRules, want) {
		t.Fatalf("rules:\n got %+v\nwant %+v", c.MergeRules, want)
	}
	if len(c.Options) != len(want) {
		t.Fatalf("%d options for %d rules", len(c.Options), len(want))
	}
	if o := c.Options[2]; o.Command != "go mod tidy" || o.Line != 5 || string(o.JSON()) != `{"command":"go mod tidy"}` {
		t.Errorf("go.sum options = %+v json %s", o, o.JSON())
	}
	if o := c.Options[3]; o.AllowAutoMerge || string(o.JSON()) != `{"allow_auto_merge":false}` {
		t.Errorf("openapi options = %+v json %s", o, o.JSON())
	}
	if o := c.Options[0]; o.JSON() != nil || o.Line != 3 {
		t.Errorf("plain rule options = %+v json %s", o, o.JSON())
	}
	if len(c.Retention) != 0 {
		t.Errorf("retention = %+v, want none", c.Retention)
	}
	for path, s := range map[string]core.Strategy{
		"CHANGELOG.md":             core.StrategyAppend,
		"go.sum":                   core.StrategyRegenerate,
		"migrations/0001_init.sql": core.StrategyText,
		"assets/logo.png":          core.StrategyNone,
		"internal/merge/diff3.go":  core.StrategyText,
	} {
		if got := StrategyFor(c.MergeRules, path); got != s {
			t.Errorf("StrategyFor(%q) = %d, want %d", path, got, s)
		}
	}

	kb, err := ConfigParser{}.Parse("/kb/", []byte(kbRepoConfig))
	if err != nil {
		t.Fatal(err)
	}
	if len(kb.MergeRules) != 4 || kb.MergeRules[2].Strategy != core.StrategyJSON {
		t.Fatalf("kb rules = %+v", kb.MergeRules)
	}
	wantRet := []core.RetentionRule{
		{Ord: 1, Pattern: "topics/*/state/**", KeepVersions: 20, KeepDays: 7, Export: core.ExportSkip, Line: 12},
		{Ord: 2, Pattern: "topics/*/owners.json", KeepVersions: 5, Export: core.ExportSkip, Line: 15},
	}
	if !reflect.DeepEqual(kb.Retention, wantRet) {
		t.Fatalf("retention:\n got %+v\nwant %+v", kb.Retention, wantRet)
	}
	kc, _ := ParseConfig("/kb/", []byte(kbRepoConfig))
	if o := kc.Options[2]; !reflect.DeepEqual(o.ArrayKeys, map[string]string{"scopes": "id"}) {
		t.Errorf("array_keys = %+v", o.ArrayKeys)
	}
	if got := StrategyFor(kb.MergeRules, "topics/a/timeline.md"); got != core.StrategyAppend {
		t.Errorf("timeline.md strategy %d", got)
	}
	if r := (RetentionMatcher{}).Match(core.RetentionRuleSet{Rules: kb.Retention}, "topics/a/owners.json"); r == nil || r.KeepVersions != 5 {
		t.Errorf("owners.json retention = %+v", r)
	}
}

func TestParseValidForms(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		rules []core.MergeRule
		ret   []core.RetentionRule
	}{
		{name: "empty file"},
		{name: "only comments", in: "# nothing here\n\n   # still nothing\n"},
		{name: "empty sections", in: "rules:\nretention:\n"},
		{name: "empty flow lists", in: "rules: []\nretention: []\n"},
		{name: "document marker", in: "---\nrules:\n  - paths: [a]\n    strategy: text\n",
			rules: []core.MergeRule{{Pattern: "a", Strategy: core.StrategyText, AllowAutoMerge: true}}},
		{name: "block list of paths", in: "rules:\n  - paths:\n      - \"a.md\"\n      - 'b.md'\n      - c.md\n    strategy: append\n",
			rules: []core.MergeRule{
				{Pattern: "a.md", Strategy: core.StrategyAppend, AllowAutoMerge: true},
				{Pattern: "b.md", Strategy: core.StrategyAppend, AllowAutoMerge: true},
				{Pattern: "c.md", Strategy: core.StrategyAppend, AllowAutoMerge: true},
			}},
		{name: "list at the key's indent", in: "rules:\n- paths:\n  - x\n  strategy: none\n",
			rules: []core.MergeRule{{Pattern: "x", Strategy: core.StrategyNone, AllowAutoMerge: true}}},
		{name: "single path as a string", in: "rules:\n  - paths: \"**/*.md\"\n    strategy: text\n",
			rules: []core.MergeRule{{Pattern: "**/*.md", Strategy: core.StrategyText, AllowAutoMerge: true}}},
		{name: "keys in any order", in: "rules:\n  - strategy: append\n    paths: [log.md]\n",
			rules: []core.MergeRule{{Pattern: "log.md", Strategy: core.StrategyAppend, AllowAutoMerge: true}}},
		{name: "crlf file with bom", in: "\ufeffrules:\r\n  - paths: [\"a\"]\r\n    strategy: text\r\n",
			rules: []core.MergeRule{{Pattern: "a", Strategy: core.StrategyText, AllowAutoMerge: true}}},
		{name: "quoted strategy and hash inside quotes", in: "rules:\n  - paths: [\"notes#1.md\"]   # comment\n    strategy: \"text\"\n",
			rules: []core.MergeRule{{Pattern: "notes#1.md", Strategy: core.StrategyText, AllowAutoMerge: true}}},
		{name: "unicode pattern", in: "rules:\n  - paths: [\"文档/**\"]\n    strategy: text\n",
			rules: []core.MergeRule{{Pattern: "文档/**", Strategy: core.StrategyText, AllowAutoMerge: true}}},
		{name: "only keep_days", in: "retention:\n  - paths: [\"logs/**\"]\n    keep_days: 3\n    export: skip\n",
			ret: []core.RetentionRule{{Ord: 1, Pattern: "logs/**", KeepDays: 3, Export: core.ExportSkip, Line: 2}}},
		{name: "keep_days at MaxKeepDays", in: "retention:\n  - paths: [a]\n    keep_days: 36500\n",
			ret: []core.RetentionRule{{Ord: 1, Pattern: "a", KeepDays: MaxKeepDays, Export: core.ExportSkip, Line: 2}}},
		{name: "keep_versions MaxInt32", in: "retention:\n  - paths: [a]\n    keep_versions: 2147483647\n",
			ret: []core.RetentionRule{{Ord: 1, Pattern: "a", KeepVersions: math.MaxInt32, Export: core.ExportSkip, Line: 2}}},
		{name: "ord counts patterns", in: "retention:\n  - paths: [a, b]\n    keep_versions: 1\n  - paths: [c]\n    keep_versions: 2\n",
			ret: []core.RetentionRule{
				{Ord: 1, Pattern: "a", KeepVersions: 1, Export: core.ExportSkip, Line: 2},
				{Ord: 2, Pattern: "b", KeepVersions: 1, Export: core.ExportSkip, Line: 2},
				{Ord: 3, Pattern: "c", KeepVersions: 2, Export: core.ExportSkip, Line: 4},
			}},
		{name: "retention before rules", in: "retention:\n  - paths: [x]\n    keep_versions: 1\nrules:\n  - paths: [x]\n    strategy: append\n",
			rules: []core.MergeRule{{Pattern: "x", Strategy: core.StrategyAppend, AllowAutoMerge: true}},
			ret:   []core.RetentionRule{{Ord: 1, Pattern: "x", KeepVersions: 1, Export: core.ExportSkip, Line: 2}}},
		{name: "allow_auto_merge true", in: "rules:\n  - paths: [a]\n    strategy: text\n    allow_auto_merge: true\n",
			rules: []core.MergeRule{{Pattern: "a", Strategy: core.StrategyText, AllowAutoMerge: true}}},
		{name: "flow mapping entry", in: "rules:\n  - {paths: [a], strategy: append}\n",
			rules: []core.MergeRule{{Pattern: "a", Strategy: core.StrategyAppend, AllowAutoMerge: true}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ConfigParser{}.Parse("/r/", []byte(c.in))
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if !reflect.DeepEqual(got.MergeRules, c.rules) {
				t.Errorf("rules:\n got %+v\nwant %+v", got.MergeRules, c.rules)
			}
			if !reflect.DeepEqual(got.Retention, c.ret) {
				t.Errorf("retention:\n got %+v\nwant %+v", got.Retention, c.ret)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		line   int
		field  string
		reason string
	}{
		{"unknown section", "rule:\n  - paths: [a]\n", 1, "rule", "unknown_field"},
		{"merge section is not a section", "merge:\n  - paths: [a]\n    strategy: text\n", 1, "merge", "unknown_field"},
		{"rules not a list", "rules: text\n", 1, "rules", "bad_value"},
		{"entry not a mapping", "rules:\n  - a.md\n", 2, "rules[0]", "bad_value"},
		{"unknown rule field", "rules:\n  - paths: [a]\n    strategy: text\n    stratgy: append\n", 4, "rules[0].stratgy", "unknown_field"},
		{"missing paths", "rules:\n  - strategy: text\n", 2, "rules[0].paths", "bad_value"},
		{"empty paths", "rules:\n  - paths: []\n    strategy: text\n", 2, "rules[0].paths", "bad_value"},
		{"null paths", "rules:\n  - paths:\n    strategy: text\n", 2, "rules[0].paths", "bad_value"},
		{"missing strategy", "rules:\n  - paths: [a]\n", 2, "rules[0].strategy", "bad_value"},
		{"unknown strategy", "rules:\n  - paths: [a]\n    strategy: union\n", 3, "rules[0].strategy", "bad_value"},
		{"ours is not a strategy", "rules:\n  - paths: [a]\n    strategy: ours\n", 3, "rules[0].strategy", "bad_value"},
		{"leading slash pattern", "rules:\n  - paths: [\"/a\"]\n    strategy: text\n", 2, "rules[0].paths[0]", "bad_pattern"},
		{"dotdot pattern", "rules:\n  - paths: [\"ok\", \"../x\"]\n    strategy: text\n", 2, "rules[0].paths[1]", "bad_pattern"},
		{"star star inside segment", "rules:\n  - paths:\n      - \"a**\"\n    strategy: text\n", 3, "rules[0].paths[0]", "bad_pattern"},
		{"pattern is a list", "rules:\n  - paths: [[a]]\n    strategy: text\n", 2, "rules[0].paths[0]", "bad_pattern"},
		{"second rule reported", "rules:\n  - paths: [a]\n    strategy: text\n  - paths: [b]\n    strategy: nope\n", 5, "rules[1].strategy", "bad_value"},
		{"command without regenerate", "rules:\n  - paths: [a]\n    strategy: text\n    command: make\n", 4, "rules[0].command", "bad_value"},
		{"empty command", "rules:\n  - paths: [go.sum]\n    strategy: regenerate\n    command: \"\"\n", 4, "rules[0].command", "bad_value"},
		{"array_keys without json", "rules:\n  - paths: [a]\n    strategy: text\n    array_keys: {a: id}\n", 4, "rules[0].array_keys", "bad_value"},
		{"array_keys not a mapping", "rules:\n  - paths: [a]\n    strategy: json\n    array_keys: [id]\n", 4, "rules[0].array_keys", "bad_value"},
		{"allow_auto_merge not bool", "rules:\n  - paths: [a]\n    strategy: text\n    allow_auto_merge: no\n", 4, "rules[0].allow_auto_merge", "bad_value"},
		{"allow_auto_merge quoted", "rules:\n  - paths: [a]\n    strategy: text\n    allow_auto_merge: \"false\"\n", 4, "rules[0].allow_auto_merge", "bad_value"},
		{"retention missing keep", "retention:\n  - paths: [a]\n", 2, "retention[0]", "missing_keep"},
		{"retention only export", "retention:\n  - paths: [a]\n    export: skip\n", 2, "retention[0]", "missing_keep"},
		{"keep_versions zero", "retention:\n  - paths: [a]\n    keep_versions: 0\n", 3, "retention[0].keep_versions", "below_minimum"},
		{"keep_days negative", "retention:\n  - paths: [a]\n    keep_versions: 3\n    keep_days: -1\n", 4, "retention[0].keep_days", "below_minimum"},
		{"keep_versions not a number", "retention:\n  - paths: [a]\n    keep_versions: lots\n", 3, "retention[0].keep_versions", "bad_value"},
		{"keep_versions quoted", "retention:\n  - paths: [a]\n    keep_versions: \"5\"\n", 3, "retention[0].keep_versions", "bad_value"},
		{"keep_versions fraction", "retention:\n  - paths: [a]\n    keep_versions: 1.5\n", 3, "retention[0].keep_versions", "bad_value"},
		{"keep_days too large", "retention:\n  - paths: [a]\n    keep_days: 99999999999\n", 3, "retention[0].keep_days", "bad_value"},
		{"keep_days above MaxKeepDays", "retention:\n  - paths: [a]\n    keep_days: 36501\n", 3, "retention[0].keep_days", "bad_value"},
		{"keep_days 200000", "retention:\n  - paths: [a]\n    keep_versions: 1\n    keep_days: 200000\n", 4, "retention[0].keep_days", "bad_value"},
		{"keep_days MaxInt32", "retention:\n  - paths: [a]\n    keep_days: 2147483647\n", 3, "retention[0].keep_days", "bad_value"},
		{"keep_versions above MaxInt32", "retention:\n  - paths: [a]\n    keep_versions: 2147483648\n", 3, "retention[0].keep_versions", "bad_value"},
		{"export other value", "retention:\n  - paths: [a]\n    keep_days: 1\n    export: full\n", 4, "retention[0].export", "bad_value"},
		{"retention unknown field", "retention:\n  - paths: [a]\n    keep: 3\n", 3, "retention[0].keep", "unknown_field"},
		{"retention bad pattern", "retention:\n  - paths: [\"a//b\"]\n    keep_days: 1\n", 2, "retention[0].paths[0]", "bad_pattern"},
		{"second retention entry", "retention:\n  - paths: [a]\n    keep_days: 1\n  - paths: [b]\n", 4, "retention[1]", "missing_keep"},
		{"top level list", "- a\n- b\n", 1, "", "syntax"},
		{"top level scalar", "hello\n", 1, "", "syntax"},
		{"unquoted star pattern", "rules:\n  - paths: [**/*.md]\n    strategy: text\n", 2, "", "syntax"},
		{"alias", "rules: *x\n", 1, "", "syntax"},
		{"tab indentation", "rules:\n\t- paths: [a]\n", 2, "", "syntax"},
		{"unclosed flow list", "rules:\n  - paths: [a,\n      b]\n    strategy: text\n", 2, "", "syntax"},
		{"unterminated quote", "rules:\n  - paths: [\"a]\n", 2, "", "syntax"},
		{"bad indentation", "rules:\n  - paths: [a]\n      strategy: text\n", 3, "", "syntax"},
		{"duplicate key", "rules:\n  - paths: [a]\n    strategy: text\n    strategy: append\n", 4, "", "syntax"},
		{"duplicate section", "rules: []\nrules: []\n", 2, "", "syntax"},
		{"block scalar", "rules:\n  - paths: [a]\n    strategy: |\n      text\n", 3, "", "syntax"},
		{"two documents", "rules: []\n---\nretention: []\n", 2, "", "syntax"},
		{"not utf-8", "rules: [\xff]\n", 1, "", "syntax"},
		{"nested mapping on one line", "rules:\n  - paths: a: b\n", 2, "", "syntax"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ConfigParser{}.Parse("/kb/", []byte(c.in))
			d := configDetails(t, err)
			if d.File != "/kb/.hum/merge.yaml" || d.Line != c.line || d.Field != c.field || d.Reason != c.reason {
				t.Errorf("details = %+v, want line %d field %q reason %q (err %v)", *d, c.line, c.field, c.reason, err)
			}
		})
	}
}

func configDetails(t *testing.T, err error) *core.ConfigInvalidDetails {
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

func TestParseTooLarge(t *testing.T) {
	big := "# " + strings.Repeat("x", MaxConfigSize) + "\n"
	if d := configDetails(t, func() error { _, err := ParseConfig("/r/", []byte(big)); return err }()); d.Reason != "syntax" {
		t.Errorf("reason %q", d.Reason)
	}
}

func TestConfigFileName(t *testing.T) {
	for repo, want := range map[string]string{
		"/kb/": "/kb/.hum/merge.yaml",
		"/kb":  "/kb/.hum/merge.yaml",
		"kb":   "/kb/.hum/merge.yaml",
	} {
		if got := configFile(repo); got != want {
			t.Errorf("configFile(%q) = %q, want %q", repo, got, want)
		}
	}
}

func TestSameRetention(t *testing.T) {
	a, _ := ConfigParser{}.Parse("/kb/", []byte(kbRepoConfig))
	// Same rules, different lines and rules: section: still the same.
	moved := "# moved down\n\nretention:\n  - paths: [\"topics/*/state/**\"]\n    keep_versions: 20\n    keep_days: 7\n  - paths: [\"topics/*/owners.json\"]\n    keep_versions: 5\n"
	b, _ := ConfigParser{}.Parse("/kb/", []byte(moved))
	if !SameRetention(a.Retention, b.Retention) {
		t.Error("same rules on other lines compared different")
	}
	lowered := strings.Replace(moved, "keep_versions: 20", "keep_versions: 10", 1)
	c, _ := ConfigParser{}.Parse("/kb/", []byte(lowered))
	if SameRetention(a.Retention, c.Retention) {
		t.Error("lowered keep_versions compared the same")
	}
	if SameRetention(a.Retention, nil) || !SameRetention(nil, nil) {
		t.Error("empty sections compared wrong")
	}
}

func TestStrategyName(t *testing.T) {
	for name, s := range strategyNames {
		if StrategyName(s) != name {
			t.Errorf("StrategyName(%d) = %q, want %q", s, StrategyName(s), name)
		}
	}
	if StrategyName(0) != "" {
		t.Error("unknown strategy has a name")
	}
}

func FuzzParseConfig(f *testing.F) {
	f.Add([]byte(humRepoConfig))
	f.Add([]byte(kbRepoConfig))
	f.Add([]byte("rules:\n- paths:\n  - x\n  strategy: none\n"))
	f.Add([]byte("retention:\n  - {paths: [a], keep_days: 1}\n"))
	f.Add([]byte("rules: [ {paths: [\"a\\u00e9\"], strategy: text} ]\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		c, err := ParseConfig("/r/", data)
		if err != nil {
			var ce *core.Error
			if !errors.As(err, &ce) || ce.Code != apierr.InvalidArgument {
				t.Fatalf("err = %v, want INVALID_ARGUMENT", err)
			}
			d, ok := ce.Details.(*core.ConfigInvalidDetails)
			if !ok || d.Line < 1 || d.Reason == "" {
				t.Fatalf("bad details %+v", ce.Details)
			}
			return
		}
		if len(c.Options) != len(c.MergeRules) {
			t.Fatal("options not aligned with rules")
		}
		for _, r := range c.MergeRules {
			if checkPattern(r.Pattern) != "" || StrategyName(r.Strategy) == "" || !r.AllowAutoMerge {
				t.Fatalf("bad compiled rule %+v", r)
			}
		}
		for i, r := range c.Retention {
			if r.Ord != i+1 || checkPattern(r.Pattern) != "" || (r.KeepVersions < 1 && r.KeepDays < 1) || r.KeepVersions < 0 || r.KeepDays < 0 {
				t.Fatalf("bad compiled retention rule %+v", r)
			}
		}
	})
}
