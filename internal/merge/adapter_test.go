package merge

import (
	"bytes"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// Merge3ArrayKeys is Merge3With with the keys as a plain map.
func TestMerge3ArrayKeys(t *testing.T) {
	base := []byte(`{"scopes": [{"id": "a", "v": 1}, {"id": "b", "v": 1}]}`)
	target := []byte(`{"scopes": [{"id": "a", "v": 2}, {"id": "b", "v": 1}]}`)
	draft := []byte(`{"scopes": [{"id": "a", "v": 1}, {"id": "b", "v": 3}]}`)
	var m Merger
	out, ok, _, err := m.Merge3ArrayKeys(core.StrategyJSON, map[string]string{"scopes": "id"}, base, target, draft)
	if err != nil || !ok {
		t.Fatalf("keyed: ok=%v err=%v", ok, err)
	}
	want, _, _, _ := m.Merge3With(core.StrategyJSON, MergeOptions{ArrayKeys: map[string]string{"scopes": "id"}}, base, target, draft)
	if !bytes.Equal(out, want) {
		t.Fatalf("got %s want %s", out, want)
	}
	if _, ok, hunks, err := m.Merge3ArrayKeys(core.StrategyJSON, nil, base, target, draft); err != nil || ok || len(hunks) == 0 {
		t.Fatalf("unkeyed: ok=%v hunks=%d err=%v", ok, len(hunks), err)
	}
}

// OptionsJSON is index-aligned with Parse's MergeRules.
func TestConfigParserOptionsJSON(t *testing.T) {
	src := []byte("rules:\n" +
		"  - paths: [\"a/*.json\", \"b/*.json\"]\n" +
		"    strategy: json\n" +
		"    array_keys: { scopes: id }\n" +
		"  - paths: [\"*.md\"]\n" +
		"    strategy: text\n")
	var p ConfigParser
	cfg, err := p.Parse("/kb/", src)
	if err != nil {
		t.Fatal(err)
	}
	opts, err := p.OptionsJSON("/kb/", src)
	if err != nil {
		t.Fatal(err)
	}
	if len(opts) != len(cfg.MergeRules) || len(opts) != 3 {
		t.Fatalf("%d options for %d rules", len(opts), len(cfg.MergeRules))
	}
	for i, want := range []string{`{"array_keys":{"scopes":"id"}}`, `{"array_keys":{"scopes":"id"}}`, ""} {
		if string(opts[i]) != want {
			t.Fatalf("options[%d] = %q, want %q", i, opts[i], want)
		}
	}
	if opts[2] != nil {
		t.Fatalf("options[2] = %q, want nil", opts[2])
	}
	if _, err := p.OptionsJSON("/kb/", []byte("rules: 3\n")); err == nil {
		t.Fatal("bad config: no error")
	}
}
