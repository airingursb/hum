package merge

import (
	"bytes"
	"encoding/json"
	"reflect"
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
			// Reordering alone is not a change, but target's layout is kept.
			name:   "target only reordered keys",
			base:   obj,
			target: "{\n  \"c\": 3,\n  \"b\": 2,\n  \"a\": 1\n}\n",
			draft:  "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 30\n}\n",
			want:   "{\n  \"c\": 30,\n  \"b\": 2,\n  \"a\": 1\n}\n",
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
			name:   "keyed array: draft moved an element, target changed another",
			opts:   scopesByID,
			base:   `{"scopes": [{"id": "a", "v": 1}, {"id": "b", "v": 2}, {"id": "c", "v": 3}]}`,
			target: `{"scopes": [{"id": "a", "v": 10}, {"id": "b", "v": 2}, {"id": "c", "v": 3}]}`,
			draft:  `{"scopes": [{"id": "c", "v": 3}, {"id": "a", "v": 1}, {"id": "b", "v": 2}]}`,
			want:   `{"scopes": [{"id": "c", "v": 3}, {"id": "a", "v": 10}, {"id": "b", "v": 2}]}`,
		},
		{
			name:   "keyed array: target moved an element, draft changed another",
			opts:   scopesByID,
			base:   `{"scopes": [{"id": "a", "v": 1}, {"id": "b", "v": 2}, {"id": "c", "v": 3}]}`,
			target: `{"scopes": [{"id": "c", "v": 3}, {"id": "a", "v": 1}, {"id": "b", "v": 2}]}`,
			draft:  `{"scopes": [{"id": "a", "v": 1}, {"id": "b", "v": 20}, {"id": "c", "v": 3}]}`,
			want:   `{"scopes": [{"id": "c", "v": 3}, {"id": "a", "v": 1}, {"id": "b", "v": 20}]}`,
		},
		{
			name:   "keyed array: draft moved and added, target added",
			opts:   scopesByID,
			base:   `{"scopes": [{"id": "a"}, {"id": "b"}, {"id": "c"}]}`,
			target: `{"scopes": [{"id": "a"}, {"id": "b"}, {"id": "c"}, {"id": "t"}]}`,
			draft:  `{"scopes": [{"id": "c"}, {"id": "b"}, {"id": "a"}, {"id": "d"}]}`,
			// Draft order; target's new element after c, its neighbour in target.
			want: `{"scopes": [{"id": "c"}, {"id": "t"}, {"id": "b"}, {"id": "a"}, {"id": "d"}]}`,
		},
		{
			name:   "keyed array: both moved elements the same way",
			opts:   scopesByID,
			base:   `{"scopes": [{"id": "a", "v": 1}, {"id": "b", "v": 2}, {"id": "c", "v": 3}]}`,
			target: `{"scopes": [{"id": "c", "v": 3}, {"id": "a", "v": 10}, {"id": "b", "v": 2}]}`,
			draft:  `{"scopes": [{"id": "c", "v": 3}, {"id": "a", "v": 1}, {"id": "b", "v": 20}]}`,
			want:   `{"scopes": [{"id": "c", "v": 3}, {"id": "a", "v": 10}, {"id": "b", "v": 20}]}`,
		},
		{
			name:      "keyed array: both moved elements differently",
			opts:      scopesByID,
			base:      `{"scopes": [{"id": "a", "v": 1}, {"id": "b", "v": 2}, {"id": "c", "v": 3}], "n": 0}`,
			target:    `{"scopes": [{"id": "c", "v": 3}, {"id": "a", "v": 1}, {"id": "b", "v": 2}], "n": 0}`,
			draft:     `{"scopes": [{"id": "b", "v": 2}, {"id": "a", "v": 1}, {"id": "c", "v": 3}], "n": 1}`,
			conflicts: []string{"$.scopes"},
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
			// The value is the draft's, the layout target's.
			name:   "only formatting changed on target: target's layout kept",
			base:   `{"a": 1, "b": 2}`,
			target: "{\n  \"a\": 1,\n  \"b\": 2\n}\n",
			draft:  `{"a": 1, "b": 3}`,
			want:   "{\n  \"a\": 1,\n  \"b\": 3\n}\n",
		},
		{
			name:   "only formatting changed on target, draft is not an object",
			base:   `{"a": 1}`,
			target: "{\n  \"a\": 1\n}\n",
			draft:  `[1]`,
			want:   `[1]`,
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

// Target written oddly: aligned colons, spaces inside braces, mixed and tab
// indentation, blank lines, a trailing space before a comma. The draft is
// base (plain formatting) with one deep change; target also changed
// something, so this is a real merge. Everything but the changed value must
// be target's bytes.
func TestMergeJSONKeepsTargetBytes(t *testing.T) {
	const base = `{
  "name": "kb",
  "deep": {
    "x": {
      "y": 1,
      "z": 2
    },
    "pad": [1, 2]
  },
  "list": [1, 2, 3],
  "other": 0
}
`
	const target = `{
    "name"  : "kb",
  "deep":{
        "x" : { "y": 1,   "z": 2 }   ,

     "pad":   [ 1,2 ]
  },

	"list"	: [ 1, 2, 3 ],
  "other" :   5
}

`
	cases := []struct{ name, target, draft, want string }{
		{
			name:   "deep value changed",
			target: target,
			draft:  strings.Replace(base, `"z": 2`, `"z": 3`, 1),
			want:   strings.Replace(target, `"z": 2`, `"z": 3`, 1),
		},
		{
			name:   "CRLF target",
			target: strings.ReplaceAll(target, "\n", "\r\n"),
			draft:  strings.Replace(base, `"z": 2`, `"z": 3`, 1),
			want:   strings.ReplaceAll(strings.Replace(target, `"z": 2`, `"z": 3`, 1), "\n", "\r\n"),
		},
		{
			name:   "deep member deleted",
			target: target,
			draft:  strings.Replace(base, ",\n    \"pad\": [1, 2]", "", 1),
			want:   strings.Replace(target, "   ,\n\n     \"pad\":   [ 1,2 ]", "", 1),
		},
		{
			name:   "first member deleted",
			target: target,
			draft:  strings.Replace(base, "\"name\": \"kb\",\n  ", "", 1),
			want:   strings.Replace(target, "\n    \"name\"  : \"kb\",", "", 1),
		},
		{
			name:   "deep member added: only that member is new",
			target: target,
			draft:  strings.Replace(base, `"z": 2`, `"z": 2, "w": [true]`, 1),
			want:   strings.Replace(target, `"z": 2`, `"z": 2,   "w": [true]`, 1),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, ok, _, paths := mj(t, MergeOptions{}, base, c.target, c.draft)
			if !ok || out != c.want {
				t.Fatalf("ok=%v paths=%v\n%q\nwant\n%q", ok, paths, out, c.want)
			}
		})
	}

	// A keyed array: target's elements keep their bytes, the moved and the
	// changed one included.
	const kb = "{\"scopes\": [\n  {\"id\": \"a\", \"v\": 1},\n  {\"id\": \"b\", \"v\": 2},\n  {\"id\": \"c\", \"v\": 3}\n]}\n"
	const kt = "{\"scopes\": [\n  { \"id\":\"a\" , \"v\":1 },\n\n  { \"id\":\"b\" , \"v\":2 },\n  { \"id\":\"c\" , \"v\":3 }\n], \"n\": 1}\n"
	kd := strings.Replace(kb, "  {\"id\": \"c\", \"v\": 3}\n", "", 1)
	kd = strings.Replace(kd, "[\n", "[\n  {\"id\": \"c\", \"v\": 30},\n", 1)
	kd = strings.Replace(kd, "\"v\": 2},", "\"v\": 2}", 1)
	out, ok, _, paths := mj(t, scopesByID, kb, kt, kd)
	want := "{\"scopes\": [\n  { \"id\":\"c\" , \"v\":30 },\n  { \"id\":\"a\" , \"v\":1 },\n\n  { \"id\":\"b\" , \"v\":2 }\n], \"n\": 1}\n"
	if !ok || out != want {
		t.Fatalf("keyed: ok=%v paths=%v\n%q\nwant\n%q", ok, paths, out, want)
	}
}

func TestMergeJSONNodeCap(t *testing.T) {
	if n := countJSONValues([]byte(`{"a": [1, 2], "b,{": "x\"["}`)); n != 5 {
		t.Fatalf("countJSONValues = %d, want 5", n)
	}
	base, target, draft := "{\n\"a\": 1,\n\"b\": 2\n}\n", "{\n\"a\": 3,\n\"b\": 2\n}\n", "{\n\"a\": 1,\n\"b\": 4\n}\n"
	if _, ok, _, _, done := mergeJSON(MergeOptions{}, []byte(base), []byte(target), []byte(draft)); !done || !ok {
		t.Fatal("under the cap: json merge should run")
	}
	defer func(n int) { maxJSONNodes = n }(maxJSONNodes)
	maxJSONNodes = 8 // 3 values per side
	if _, _, _, _, done := mergeJSON(MergeOptions{}, []byte(base), []byte(target), []byte(draft)); done {
		t.Fatal("over the cap: json merge should give up")
	}
	got, ok, h, err := Merger{}.Merge3(core.StrategyJSON, []byte(base), []byte(target), []byte(draft))
	want, wok, wh, _ := Merger{}.Merge3(core.StrategyText, []byte(base), []byte(target), []byte(draft))
	if err != nil || ok != wok || !bytes.Equal(got, want) || !reflect.DeepEqual(h, wh) {
		t.Fatalf("over the cap: json %q %v %+v, text %q %v %+v", got, ok, h, want, wok, wh)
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
