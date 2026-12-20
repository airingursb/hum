package merge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

var scopesByID = MergeOptions{ArrayKeys: map[string]string{"scopes": "id"}}

// mj runs the json strategy through Merger and, for the paths, mergeJSON.
func mj(t *testing.T, opts MergeOptions, base, target, draft string) (string, bool, []core.Hunk, []string) {
	t.Helper()
	out, ok, hunks, err := Merger{}.Merge3With(core.StrategyJSON, opts, []byte(base), []byte(target), []byte(draft))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	if _, _, _, cs, done := mergeJSON(opts, []byte(base), []byte(target), []byte(draft)); done {
		for _, c := range cs {
			paths = append(paths, c.path)
		}
	}
	if ok && !json.Valid(out) && json.Valid([]byte(target)) && json.Valid([]byte(draft)) && json.Valid([]byte(base)) {
		t.Fatalf("merged output is not valid JSON: %q", out)
	}
	return string(out), ok, hunks, paths
}

func TestMergeJSONTable(t *testing.T) {
	const obj = "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 3\n}\n"
	const scopes = `{
  "name": "kb",
  "scopes": [
    {"id": "a", "v": 1},
    {"id": "b", "v": 2}
  ]
}
`
	cases := []struct {
		name                string
		opts                MergeOptions
		base, target, draft string
		want                string   // merged output when clean
		conflicts           []string // JSON paths when not clean
	}{
		{
			name:   "different keys changed: both kept",
			base:   obj,
			target: "{\n  \"a\": 10,\n  \"b\": 2,\n  \"c\": 3\n}\n",
			draft:  "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 30\n}\n",
			want:   "{\n  \"a\": 10,\n  \"b\": 2,\n  \"c\": 30\n}\n",
		},
		{
			name:   "same key to same value: no conflict",
			base:   obj,
			target: "{\n  \"a\": 5,\n  \"b\": 20,\n  \"c\": 3\n}\n",
			draft:  "{\n  \"a\": 5,\n  \"b\": 2,\n  \"c\": 30\n}\n",
			want:   "{\n  \"a\": 5,\n  \"b\": 20,\n  \"c\": 30\n}\n",
		},
		{
			name:      "same key to different values: conflict at the key",
			base:      obj,
			target:    "{\n  \"a\": 5,\n  \"b\": 2,\n  \"c\": 3\n}\n",
			draft:     "{\n  \"a\": 6,\n  \"b\": 2,\n  \"c\": 30\n}\n",
			conflicts: []string{"$.a"},
		},
		{
			name:      "deleted on one side, changed on the other",
			base:      obj,
			target:    "{\n  \"a\": 1,\n  \"c\": 3\n}\n",
			draft:     "{\n  \"a\": 1,\n  \"b\": 22,\n  \"c\": 30\n}\n",
			conflicts: []string{"$.b"},
		},
		{
			name:      "changed on target, deleted on draft",
			base:      obj,
			target:    "{\n  \"a\": 1,\n  \"b\": 22,\n  \"c\": 3\n}\n",
			draft:     "{\n  \"a\": 1,\n  \"c\": 30\n}\n",
			conflicts: []string{"$.b"},
		},
		{
			name:   "deleted on one side, untouched on the other",
			base:   obj,
			target: "{\n  \"a\": 1,\n  \"c\": 3\n}\n",
			draft:  "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 30\n}\n",
			want:   "{\n  \"a\": 1,\n  \"c\": 30\n}\n",
		},
		{
			name:   "new keys: target order, draft keys after their draft neighbour",
			base:   obj,
			target: "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 3,\n  \"t\": true\n}\n",
			draft:  "{\n  \"d0\": 0,\n  \"a\": 1,\n  \"d1\": 1,\n  \"d2\": 2,\n  \"b\": 2,\n  \"c\": 3\n}\n",
			want:   "{\n  \"d0\": 0,\n  \"a\": 1,\n  \"d1\": 1,\n  \"d2\": 2,\n  \"b\": 2,\n  \"c\": 3,\n  \"t\": true\n}\n",
		},
		{
			name:   "target reordered keys: its order wins",
			base:   obj,
			target: "{\n  \"c\": 3,\n  \"b\": 20,\n  \"a\": 1\n}\n",
			draft:  "{\n  \"a\": 1,\n  \"b\": 2,\n  \"n\": null,\n  \"c\": 3\n}\n",
			want:   "{\n  \"c\": 3,\n  \"b\": 20,\n  \"n\": null,\n  \"a\": 1\n}\n",
		},
		{
			// Reordering alone is not a change: the draft is taken as is.
			name:   "target only reordered keys",
			base:   obj,
			target: "{\n  \"c\": 3,\n  \"b\": 2,\n  \"a\": 1\n}\n",
			draft:  "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 30\n}\n",
			want:   "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 30\n}\n",
		},
		{
			name:   "both added the same key with the same value",
			base:   `{"a": 1}`,
			target: `{"a": 2, "x": [1, 2]}`,
			draft:  `{"a": 1, "x": [1, 2]}`,
			want:   `{"a": 2, "x": [1, 2]}`,
		},
		{
			name:      "both added the same key with different values",
			base:      `{"a": 1}`,
			target:    `{"a": 1, "x": 1}`,
			draft:     `{"a": 1, "x": 2, "y": 3}`,
			conflicts: []string{"$.x"},
		},
		{
			name:   "nested objects merge key by key",
			base:   `{"o": {"p": 1, "q": 2}, "z": 0}`,
			target: `{"o": {"p": 10, "q": 2}, "z": 0}`,
			draft:  `{"o": {"p": 1, "q": 20, "r": {"s": 1}}, "z": 0}`,
			want:   `{"o": {"p": 10, "q": 20, "r": {"s": 1}}, "z": 0}`,
		},
		{
			name:      "nested conflict path and an object replaced by a scalar",
			base:      `{"o": {"p": {"deep": 1}, "my key": 2}}`,
			target:    `{"o": {"p": "flat", "my key": 3}}`,
			draft:     `{"o": {"p": {"deep": 2}, "my key": 4}}`,
			conflicts: []string{"$.o.p", `$.o["my key"]`},
		},
		{
			name:      "array without array_keys: changed differently on both sides",
			base:      `{"tags": ["a", "b"]}`,
			target:    `{"tags": ["a", "b", "c"]}`,
			draft:     `{"tags": ["a", "b", "d"]}`,
			conflicts: []string{"$.tags"},
		},
		{
			name:   "array without array_keys: changed on one side only",
			base:   `{"tags": ["a", "b"], "n": 1}`,
			target: `{"tags": ["b", "a"], "n": 1}`,
			draft:  `{"tags": ["a", "b"], "n": 2}`,
			want:   `{"tags": ["b", "a"], "n": 2}`,
		},
		{
			name:      "keyed array is compared whole without options",
			base:      scopes,
			target:    strings.Replace(scopes, `"v": 1`, `"v": 10`, 1),
			draft:     strings.Replace(scopes, `"v": 2`, `"v": 20`, 1),
			conflicts: []string{"$.scopes"},
		},
		{
			name:   "keyed array: different elements changed",
			opts:   scopesByID,
			base:   scopes,
			target: strings.Replace(scopes, `"v": 1`, `"v": 10`, 1),
			draft:  strings.Replace(scopes, `"v": 2`, `"v": 20`, 1),
			want: `{
  "name": "kb",
  "scopes": [
    {"id": "a", "v": 10},
    {"id": "b", "v": 20}
  ]
}
`,
		},
		{
			name:   "keyed array: elements added on both sides, one removed",
			opts:   scopesByID,
			base:   `{"scopes": [{"id": "a"}, {"id": "b"}, {"id": "c"}]}`,
			target: `{"scopes": [{"id": "a"}, {"id": "b"}, {"id": "c"}, {"id": "t"}]}`,
			draft:  `{"scopes": [{"id": "a"}, {"id": "d"}, {"id": "c"}]}`,
			want:   `{"scopes": [{"id": "a"}, {"id": "d"}, {"id": "c"}, {"id": "t"}]}`,
		},
		{
			name:      "keyed array: element removed on one side, changed on the other",
			opts:      scopesByID,
			base:      `{"scopes": [{"id": "a", "v": 1}, {"id": "b", "v": 2}]}`,
			target:    `{"scopes": [{"id": "a", "v": 1}]}`,
			draft:     `{"scopes": [{"id": "a", "v": 1}, {"id": "b", "v": 3}, {"id": "c"}]}`,
			conflicts: []string{`$.scopes[id="b"]`},
		},
		{
			name:      "keyed array: same element changed differently",
			opts:      scopesByID,
			base:      `{"scopes": [{"id": 1, "v": 1, "w": 1}]}`,
			target:    `{"scopes": [{"id": 1, "v": 2, "w": 1}]}`,
			draft:     `{"scopes": [{"id": 1, "v": 3, "w": 5}]}`,
			conflicts: []string{`$.scopes[id=1].v`},
		},
		{
			name:   "keyed array nested in a keyed element",
			opts:   MergeOptions{ArrayKeys: map[string]string{"scopes": "id", "rules": "name"}},
			base:   `{"scopes": [{"id": "a", "rules": [{"name": "r1", "on": true}]}]}`,
			target: `{"scopes": [{"id": "a", "rules": [{"name": "r1", "on": false}]}]}`,
			draft:  `{"scopes": [{"id": "a", "rules": [{"name": "r1", "on": true}, {"name": "r2"}]}]}`,
			want:   `{"scopes": [{"id": "a", "rules": [{"name": "r1", "on": false}, {"name": "r2"}]}]}`,
		},
		{
			name:      "keyed array whose elements lack the key: compared whole",
			opts:      scopesByID,
			base:      `{"scopes": [{"id": "a"}, {"x": 1}]}`,
			target:    `{"scopes": [{"id": "a", "v": 1}, {"x": 1}]}`,
			draft:     `{"scopes": [{"id": "a"}, {"x": 2}]}`,
			conflicts: []string{"$.scopes"},
		},
		{
			name:      "keyed array with a duplicate key: compared whole",
			opts:      scopesByID,
			base:      `{"scopes": [{"id": "a"}, {"id": "a"}]}`,
			target:    `{"scopes": [{"id": "a", "v": 1}, {"id": "a"}]}`,
			draft:     `{"scopes": [{"id": "a"}, {"id": "a", "v": 2}]}`,
			conflicts: []string{"$.scopes"},
		},
		{
			name:      "top-level keyed array is not keyed (no field)",
			opts:      MergeOptions{ArrayKeys: map[string]string{"": "id"}},
			base:      `[{"id": 1}]`,
			target:    `[{"id": 1}, {"id": 2}]`,
			draft:     `[{"id": 1}, {"id": 3}]`,
			conflicts: []string{"$"},
		},
		{
			name:   "numbers keep their text",
			base:   `{"big": 12345678901234567890, "f": 1.50, "e": 1E3, "x": 0}`,
			target: `{"big": 12345678901234567890, "f": 1.50, "e": 1E3, "x": 1}`,
			draft:  `{"big": 12345678901234567890, "f": 1.50, "e": 1E3, "x": 0, "y": -0.0}`,
			want:   `{"big": 12345678901234567890, "f": 1.50, "e": 1E3, "x": 1, "y": -0.0}`,
		},
		{
			name:   "strings compared decoded, escapes kept",
			base:   `{"s": "A", "u": "é", "n": 1}`,
			target: `{"s": "A", "u": "é", "n": 2}`,
			draft:  `{"s": "A", "u": "é", "n": 1, "k\"q": "<\/>"}`,
			want:   `{"s": "A", "u": "é", "n": 2, "k\"q": "<\/>"}`,
		},
		{
			name:   "4-space indent and no final newline follow target",
			base:   "{\n  \"a\": 1,\n  \"b\": 2\n}\n",
			target: "{\n    \"a\": 1,\n    \"b\": 2,\n    \"t\": {\"x\": [1]}\n}",
			draft:  "{\"a\":1,\"b\":3}",
			want:   "{\n    \"a\": 1,\n    \"b\": 3,\n    \"t\": {\"x\": [1]}\n}",
		},
		{
			name:   "values the draft wrote on one line stay on one line",
			base:   "{\n  \"a\": 1\n}\n",
			target: "{\n  \"a\": 2\n}\n",
			draft:  "{\n  \"a\": 1,\n  \"b\": {\"c\": [1, 2], \"d\": {}},\n  \"e\": {\n    \"f\": [3]\n  }\n}\n",
			want:   "{\n  \"a\": 2,\n  \"b\": {\"c\": [1, 2], \"d\": {}},\n  \"e\": {\n    \"f\": [3]\n  }\n}\n",
		},
		{
			name:   "tab indent, CRLF, surrounding whitespace",
			base:   "{\r\n\t\"a\": 1,\r\n\t\"b\": 2\r\n}\r\n",
			target: "\r\n{\r\n\t\"a\": 10,\r\n\t\"b\": 2\r\n}\r\n\r\n",
			draft:  "{\r\n\t\"a\": 1,\r\n\t\"b\": 2,\r\n\t\"c\": []\r\n}\r\n",
			want:   "\r\n{\r\n\t\"a\": 10,\r\n\t\"b\": 2,\r\n\t\"c\": []\r\n}\r\n\r\n",
		},
		{
			name:   "compact target stays compact",
			base:   `{"a":1,"b":2}`,
			target: `{"a":10,"b":2}`,
			draft:  "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": {\"d\": [1, 2]}\n}\n",
			want:   `{"a":10,"b":2,"c":{"d":[1,2]}}`,
		},
		{
			name:   "compact with spaces after , and :",
			base:   `{"a": 1, "b": 2}`,
			target: `{"a": 10, "b": 2}`,
			draft:  `{"a": 1, "b": 2, "c": [3]}`,
			want:   `{"a": 10, "b": 2, "c": [3]}`,
		},
		{
			name:   "indented top-level array",
			base:   "[\n  {\"a\": 1},\n  2\n]\n",
			target: "[\n  {\"a\": 1},\n  3\n]\n",
			draft:  "[\n  {\"a\": 1},\n  2\n]\n",
			want:   "[\n  {\"a\": 1},\n  3\n]\n",
		},
		{
			name:      "top level changed from object to array",
			base:      `{"a": 1}`,
			target:    `[1]`,
			draft:     `{"a": 2}`,
			conflicts: []string{"$"},
		},
		{
			name:   "only formatting changed on target: draft taken as is",
			base:   `{"a": 1, "b": 2}`,
			target: "{\n  \"a\": 1,\n  \"b\": 2\n}\n",
			draft:  `{"a": 1, "b": 3}`,
			want:   `{"a": 1, "b": 3}`,
		},
		{
			name:   "both made the same change, formatted differently: target taken",
			base:   `{"a": 1}`,
			target: "{\n  \"a\": 2\n}\n",
			draft:  `{"a":2}`,
			want:   "{\n  \"a\": 2\n}\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, ok, hunks, paths := mj(t, c.opts, c.base, c.target, c.draft)
			if c.conflicts == nil {
				if !ok || out != c.want {
					t.Fatalf("got ok=%v paths=%v\n%s\nwant\n%s", ok, paths, out, c.want)
				}
				return
			}
			if ok {
				t.Fatalf("want conflicts %v, merged to\n%s", c.conflicts, out)
			}
			if !reflect.DeepEqual(paths, c.conflicts) || len(hunks) != len(paths) {
				t.Fatalf("conflict paths %v (%d hunks), want %v", paths, len(hunks), c.conflicts)
			}
		})
	}
}

func TestMergeJSONHunks(t *testing.T) {
	base := "{\n  \"a\": 1,\n  \"b\": {\n    \"x\": 1\n  },\n  \"c\": 3\n}\n"
	target := "{\n  \"a\": 1,\n  \"b\": {\n    \"x\": 2\n  },\n  \"c\": 3\n}\n"
	draft := "{\n  \"a\": 1,\n  \"c\": 3\n}\n"
	_, ok, hunks, paths := mj(t, MergeOptions{}, base, target, draft)
	if ok || len(hunks) != 1 || paths[0] != "$.b" {
		t.Fatalf("ok=%v paths=%v hunks=%+v", ok, paths, hunks)
	}
	want := core.Hunk{
		BaseLines:   core.LineRange{From: 3, To: 5},
		TargetLines: core.LineRange{From: 3, To: 5},
		// Absent in the draft: empty range before the closing brace (line 4).
		DraftLines: core.LineRange{From: 4, To: 3},
		Base:       "  \"b\": {\n    \"x\": 1\n  },\n",
		Target:     "  \"b\": {\n    \"x\": 2\n  },\n",
	}
	if hunks[0] != want {
		t.Fatalf("hunk = %+v\nwant   %+v", hunks[0], want)
	}

	// A conflict deep inside: only the member's own line.
	_, ok, hunks, _ = mj(t, MergeOptions{}, base, target, strings.Replace(target, `"x": 2`, `"x": 3`, 1))
	want = core.Hunk{
		BaseLines: core.LineRange{From: 4, To: 4}, TargetLines: core.LineRange{From: 4, To: 4},
		DraftLines: core.LineRange{From: 4, To: 4},
		Base:       "    \"x\": 1\n", Target: "    \"x\": 2\n", Draft: "    \"x\": 3\n",
	}
	if ok || len(hunks) != 1 || hunks[0] != want {
		t.Fatalf("hunks = %+v\nwant %+v", hunks, want)
	}

	// Long values are dropped from the hunk; the line ranges stay.
	long := `{"a": "` + strings.Repeat("x", HunkTextLimit) + `"}`
	_, ok, hunks, _ = mj(t, MergeOptions{}, `{"a": "b"}`, long, `{"a": "c"}`)
	if ok || len(hunks) != 1 || !hunks[0].Truncated || hunks[0].Target != "" || hunks[0].TargetLines != (core.LineRange{From: 1, To: 1}) {
		t.Fatalf("truncation: %+v", hunks)
	}
}

func TestMergeJSONFallsBackToText(t *testing.T) {
	cases := []struct{ name, base, target, draft string }{
		{"not JSON", "a\nb\nc\n", "A\nb\nc\n", "a\nb\nC\n"},
		{"invalid on one side", "{\n\"a\": 1,\n\"b\": 2\n}\n", "{\n\"a\": 3,\n\"b\": 2\n}\n", "{\n\"a\": 1,\n\"b\": 4,\n}\n"},
		{"top-level scalar", "\"x\"\n1\n", "\"y\"\n1\n", "\"x\"\n2\n"},
		{"top-level number", "1\n", "2\n", "3\n"},
		{"duplicate key", "{\n\"a\": 1,\n\"a\": 2,\n\"b\": 0\n}\n", "{\n\"a\": 5,\n\"a\": 2,\n\"b\": 0\n}\n", "{\n\"a\": 1,\n\"a\": 2,\n\"b\": 9\n}\n"},
		{"empty base", "", "{\"a\": 1}\n", "{\"b\": 1}\n"},
	}
	for _, c := range cases {
		if _, _, _, _, done := mergeJSON(MergeOptions{}, []byte(c.base), []byte(c.target), []byte(c.draft)); done {
			t.Fatalf("%s: json merge should give up", c.name)
		}
		want, wok, wh, err := Merger{}.Merge3(core.StrategyText, []byte(c.base), []byte(c.target), []byte(c.draft))
		if err != nil {
			t.Fatal(err)
		}
		got, ok, h, err := Merger{}.Merge3(core.StrategyJSON, []byte(c.base), []byte(c.target), []byte(c.draft))
		if err != nil || ok != wok || !bytes.Equal(got, want) || !reflect.DeepEqual(h, wh) {
			t.Fatalf("%s: json %q %v %+v, text %q %v %+v", c.name, got, ok, h, want, wok, wh)
		}
	}
}

func TestMerge3WithOptionsOnlyForJSON(t *testing.T) {
	// Merge3 is Merge3With without options, for every strategy.
	for _, s := range []core.Strategy{core.StrategyText, core.StrategyAppend, core.StrategyNone, core.StrategyJSON} {
		a, aok, ah, _ := Merger{}.Merge3(s, []byte("a\nb\n"), []byte("A\nb\n"), []byte("a\nB\n"))
		b, bok, bh, _ := Merger{}.Merge3With(s, scopesByID, []byte("a\nb\n"), []byte("A\nb\n"), []byte("a\nB\n"))
		if !bytes.Equal(a, b) || aok != bok || !reflect.DeepEqual(ah, bh) {
			t.Fatalf("strategy %d differs with options", s)
		}
	}
	ro := RuleOptions{ArrayKeys: map[string]string{"scopes": "id"}}
	if !reflect.DeepEqual(ro.MergeOptions(), scopesByID) {
		t.Fatal("RuleOptions.MergeOptions")
	}
}

// ---- property test (in the spirit of #103) ----

// keyedSet is a keyed array normalised to its elements by id, so the
// reference merge below does not depend on element order.
type keyedSet map[string]any

type absentT struct{}

var absent = absentT{}

// propKeys are the array_keys of the property test: "items" by "id".
var propOpts = MergeOptions{ArrayKeys: map[string]string{"items": "id"}}

func norm(v any, field string) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = norm(e, k)
		}
		return out
	case []any:
		if field == "items" {
			out := keyedSet{}
			for _, e := range x {
				m := e.(map[string]any)
				out[string(m["id"].(json.Number))] = norm(m, "")
			}
			return out
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = norm(e, "")
		}
		return out
	}
	return v
}

func decodeNorm(t *testing.T, b []byte) any {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatalf("decode %q: %v", b, err)
	}
	return norm(v, "")
}

// refMerge is an independent reference for the json strategy on normalised
// values: the merged value, or conflict=true.
func refMerge(b, t, d any) (any, bool) {
	eq := reflect.DeepEqual
	switch {
	case eq(t, b):
		return d, false
	case eq(d, b), eq(t, d):
		return t, false
	}
	merge := func(bm, tm, dm map[string]any, mk func() map[string]any) (map[string]any, bool) {
		out := mk()
		keys := map[string]bool{}
		for _, m := range []map[string]any{bm, tm, dm} {
			for k := range m {
				keys[k] = true
			}
		}
		get := func(m map[string]any, k string) any {
			if v, ok := m[k]; ok {
				return v
			}
			return absent
		}
		for k := range keys {
			v, c := refMerge(get(bm, k), get(tm, k), get(dm, k))
			if c {
				return nil, true
			}
			if v != absent {
				out[k] = v
			}
		}
		return out, false
	}
	if bm, ok := b.(map[string]any); ok {
		tm, ok1 := t.(map[string]any)
		dm, ok2 := d.(map[string]any)
		if ok1 && ok2 {
			return merge(bm, tm, dm, func() map[string]any { return map[string]any{} })
		}
	}
	if bk, ok := b.(keyedSet); ok {
		tk, ok1 := t.(keyedSet)
		dk, ok2 := d.(keyedSet)
		if ok1 && ok2 {
			m, c := merge(bk, tk, dk, func() map[string]any { return map[string]any{} })
			if c {
				return nil, true
			}
			return keyedSet(m), false
		}
	}
	return nil, true
}

type propGen struct {
	r     *rand.Rand
	newID int
}

func (g *propGen) scalar() any {
	switch g.r.Intn(5) {
	case 0:
		return json.Number([]string{"1", "2", "2.50", "-3", "1e2"}[g.r.Intn(5)])
	case 1:
		return []string{"x", "y", "z é"}[g.r.Intn(3)]
	case 2:
		return g.r.Intn(2) == 0
	case 3:
		return nil
	}
	return []any{json.Number("1"), "t"}[:g.r.Intn(3)]
}

func (g *propGen) value(depth int) any {
	if depth >= 2 || g.r.Intn(3) > 0 {
		return g.scalar()
	}
	if g.r.Intn(3) == 0 {
		return g.items(depth + 1)
	}
	return g.object(depth + 1)
}

func (g *propGen) object(depth int) map[string]any {
	m := map[string]any{}
	for i, n := 0, g.r.Intn(5); i < n; i++ {
		k := string(rune('a' + g.r.Intn(6)))
		m[k] = g.value(depth)
	}
	if depth == 0 && g.r.Intn(2) == 0 {
		m["items"] = g.items(depth + 1)
	}
	return m
}

func (g *propGen) items(depth int) []any {
	var out []any
	for i, n := 0, g.r.Intn(4); i < n; i++ {
		out = append(out, map[string]any{"id": json.Number(fmt.Sprint(i)), "v": g.scalar()})
	}
	return out
}

func clone(v any) any {
	b, _ := json.Marshal(v)
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var out any
	_ = d.Decode(&out)
	return out
}

// mutate makes 0-3 random edits somewhere in the object tree of v.
func (g *propGen) mutate(v map[string]any) {
	for i, n := 0, g.r.Intn(4); i < n; i++ {
		obj := v
		// Walk down into a random nested object or keyed element.
		for step := 0; step < 3 && g.r.Intn(2) == 0; step++ {
			var subs []map[string]any
			keys := make([]string, 0, len(obj))
			for k := range obj {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				switch x := obj[k].(type) {
				case map[string]any:
					subs = append(subs, x)
				case []any:
					if k == "items" {
						for _, e := range x {
							subs = append(subs, e.(map[string]any))
						}
					}
				}
			}
			if len(subs) == 0 {
				break
			}
			obj = subs[g.r.Intn(len(subs))]
		}
		k := string(rune('a' + g.r.Intn(6)))
		switch op := g.r.Intn(6); {
		case op == 0:
			delete(obj, k)
		case op == 1:
			if it, ok := obj["items"].([]any); ok && len(it) > 0 {
				j := g.r.Intn(len(it))
				obj["items"] = append(it[:j:j], it[j+1:]...)
			}
		case op == 2:
			if it, ok := obj["items"].([]any); ok {
				// New ids come from a small pool so both sides sometimes add the same one.
				id := json.Number(fmt.Sprint(10 + g.r.Intn(3)))
				dup := false
				for _, e := range it {
					dup = dup || e.(map[string]any)["id"] == id
				}
				if !dup {
					obj["items"] = append(it, map[string]any{"id": id, "v": g.scalar()})
				}
			}
		default: // keys are a-f, so an element's id is never touched
			obj[k] = g.value(1)
		}
	}
}

func TestMergeJSONProperties(t *testing.T) {
	g := &propGen{r: rand.New(rand.NewSource(179))}
	clean, conflicted, merged, keyedMerged := 0, 0, 0, 0
	for i := 0; i < 4000; i++ {
		bv := g.object(0)
		tv, dv := clone(bv).(map[string]any), clone(bv).(map[string]any)
		g.mutate(tv)
		g.mutate(dv)
		base, _ := json.MarshalIndent(bv, "", "  ")
		target, _ := json.MarshalIndent(tv, "", "  ")
		target = append(target, '\n')
		draft, _ := json.Marshal(dv) // a different style: output must follow target

		nb, nt, nd := decodeNorm(t, base), decodeNorm(t, target), decodeNorm(t, draft)
		want, wantConflict := refMerge(nb, nt, nd)

		out, ok, hunks, err := Merger{}.Merge3With(core.StrategyJSON, propOpts, base, target, draft)
		if err != nil {
			t.Fatal(err)
		}
		if ok == wantConflict {
			t.Fatalf("case %d: ok=%v, reference conflict=%v\nbase   %s\ntarget %s\ndraft  %s\nout %s hunks %+v",
				i, ok, wantConflict, base, target, draft, out, hunks)
		}
		if !ok {
			// Conflicts are reported, never silently resolved.
			conflicted++
			if len(hunks) == 0 || out != nil {
				t.Fatalf("case %d: conflict without hunks or with output", i)
			}
			for _, h := range hunks {
				if h.BaseLines.From < 1 || h.TargetLines.From < 1 || h.DraftLines.From < 1 {
					t.Fatalf("case %d: bad hunk %+v", i, h)
				}
			}
		} else {
			// No change from either side is lost.
			clean++
			if !reflect.DeepEqual(nb, nt) && !reflect.DeepEqual(nb, nd) && !reflect.DeepEqual(nt, nd) {
				merged++ // a real three-way merge, not a trivial pick
				if items := func(v any) any { return v.(map[string]any)["items"] }; !reflect.DeepEqual(items(nb), items(nt)) && !reflect.DeepEqual(items(nb), items(nd)) {
					keyedMerged++
				}
			}
			if got := decodeNorm(t, out); !reflect.DeepEqual(got, want) {
				t.Fatalf("case %d: merged value differs from reference\nbase   %s\ntarget %s\ndraft  %s\nout    %s", i, base, target, draft, out)
			}
			// Written in target's style (2-space indent, final newline)
			// unless it is the draft unchanged.
			if !bytes.Equal(out, draft) {
				var re bytes.Buffer
				_ = json.Indent(&re, out, "", "  ")
				re.WriteByte('\n')
				if !bytes.Equal(bytes.TrimRight(re.Bytes(), "\n"), bytes.TrimRight(out, "\n")) || !bytes.HasSuffix(out, []byte("\n")) {
					t.Fatalf("case %d: output not in target style:\nbase %s\ntarget %s\ndraft %s\nout %s", i, base, target, draft, out)
				}
			}
		}
		// Swapping target and draft gives the same outcome and value.
		sout, sok, _, _ := Merger{}.Merge3With(core.StrategyJSON, propOpts, base, draft, target)
		if sok != ok || (ok && !reflect.DeepEqual(decodeNorm(t, sout), decodeNorm(t, out))) {
			t.Fatalf("case %d: not symmetric: %v %s / %v %s", i, ok, out, sok, sout)
		}
	}
	t.Logf("%d clean (%d both sides changed, %d both changed items), %d conflicted", clean, merged, keyedMerged, conflicted)
	if clean < 500 || conflicted < 200 || merged < 300 || keyedMerged < 30 {
		t.Fatal("generator too one-sided")
	}
}
