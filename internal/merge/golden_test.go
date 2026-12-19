package merge

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goldenDir = "../../testdata/golden/diff"

type goldenEdit struct {
	Op  string `json:"op"`
	A   *int   `json:"a"`
	B   *int   `json:"b"`
	Len int    `json:"len"`
}

type goldenCase struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
	// diff
	AHex  string       `json:"a_hex"`
	BHex  string       `json:"b_hex"`
	Edits []goldenEdit `json:"edits"`
	Hunks []struct {
		Base [2]int `json:"base"`
		New  [2]int `json:"new"`
	} `json:"hunks"`
	// merge
	BaseHex   string  `json:"base_hex"`
	OursHex   string  `json:"ours_hex"`
	TheirsHex string  `json:"theirs_hex"`
	ResultHex *string `json:"result_hex"`
	Conflicts []struct {
		Base   [2]int `json:"base"`
		Ours   [2]int `json:"ours"`
		Theirs [2]int `json:"theirs"`
	} `json:"conflicts"`
	MarkersHex string `json:"markers_hex"`
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex: %v", err)
	}
	return b
}

func TestGolden(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(goldenDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 90 {
		t.Fatalf("want 90 golden files, found %d", len(files))
	}
	var diffs, merges int
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var c goldenCase
		dec := json.NewDecoder(bytes.NewReader(raw))
		if err := dec.Decode(&c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		switch c.Kind {
		case "diff":
			diffs++
			t.Run(name, func(t *testing.T) { checkDiff(t, c) })
		case "merge":
			merges++
			t.Run(name, func(t *testing.T) { checkMerge(t, c) })
		default:
			t.Fatalf("%s: unknown kind %q", f, c.Kind)
		}
	}
	if diffs != 44 || merges != 46 {
		t.Fatalf("want 44 diff and 46 merge cases, got %d and %d", diffs, merges)
	}
}

func checkDiff(t *testing.T, c goldenCase) {
	a, b := SplitLines(unhex(t, c.AHex)), SplitLines(unhex(t, c.BHex))
	edits, ok := Myers(a, b)
	if !ok {
		t.Fatal("Myers gave up")
	}
	want := make([]Edit, 0, len(c.Edits))
	for _, e := range c.Edits {
		w := Edit{Len: e.Len}
		switch e.Op {
		case "equal":
			w.Op, w.A, w.B = OpEqual, *e.A, *e.B
		case "delete":
			w.Op, w.A = OpDelete, *e.A
		case "insert":
			w.Op, w.B = OpInsert, *e.B
		default:
			t.Fatalf("unknown op %q", e.Op)
		}
		want = append(want, w)
	}
	if !equalEdits(edits, want) {
		t.Fatalf("%s\nedits = %+v\nwant    %+v", c.Description, edits, want)
	}
	hunks, _ := DiffLines(a, b)
	if len(hunks) != len(c.Hunks) {
		t.Fatalf("%s\nhunks = %+v\nwant %+v", c.Description, hunks, c.Hunks)
	}
	for i, h := range hunks {
		w := c.Hunks[i]
		if h.Base != (Range{w.Base[0], w.Base[1]}) || h.New != (Range{w.New[0], w.New[1]}) {
			t.Fatalf("%s\nhunk %d = %+v, want %+v", c.Description, i, h, w)
		}
	}
}

func equalEdits(x, y []Edit) bool {
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

func checkMerge(t *testing.T, c goldenCase) {
	base, ours, theirs := unhex(t, c.BaseHex), unhex(t, c.OursHex), unhex(t, c.TheirsHex)
	res, err := Merge3(base, ours, theirs)
	if err != nil {
		t.Fatal(err)
	}
	if c.ResultHex != nil {
		if !res.Clean {
			t.Fatalf("%s\nwant clean, got conflicts %+v", c.Description, res.Conflicts)
		}
		if want := unhex(t, *c.ResultHex); !bytes.Equal(res.Merged, want) {
			t.Fatalf("%s\nmerged = %q\nwant     %q", c.Description, res.Merged, want)
		}
	} else {
		if res.Clean {
			t.Fatalf("%s\nwant conflicts, got clean %q", c.Description, res.Merged)
		}
		if len(res.Conflicts) != len(c.Conflicts) {
			t.Fatalf("%s\nconflicts = %+v\nwant %+v", c.Description, res.Conflicts, c.Conflicts)
		}
		for i, h := range res.Conflicts {
			w := c.Conflicts[i]
			want := ConflictHunk{
				Base:   Range{w.Base[0], w.Base[1]},
				Ours:   Range{w.Ours[0], w.Ours[1]},
				Theirs: Range{w.Theirs[0], w.Theirs[1]},
			}
			if h != want {
				t.Fatalf("%s\nconflict %d = %+v, want %+v", c.Description, i, h, want)
			}
		}
	}
	markers, err := RenderMarkers(base, ours, theirs, ScionLabels)
	if err != nil {
		t.Fatal(err)
	}
	if want := unhex(t, c.MarkersHex); !bytes.Equal(markers, want) {
		t.Fatalf("%s\nmarkers = %q\nwant      %q", c.Description, markers, want)
	}
}
