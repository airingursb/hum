package merge

import (
	"bytes"
	"math/rand"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

func TestSplitLines(t *testing.T) {
	cases := map[string][]string{
		"":         nil,
		"\n":       {"\n"},
		"a":        {"a"},
		"a\n":      {"a\n"},
		"a\nb":     {"a\n", "b"},
		"x\r\ny\n": {"x\r\n", "y\n"},
	}
	for in, want := range cases {
		got := SplitLines([]byte(in))
		if len(got) != len(want) {
			t.Fatalf("%q: got %q", in, got)
		}
		for i := range got {
			if string(got[i]) != want[i] {
				t.Fatalf("%q: got %q", in, got)
			}
		}
	}
}

func TestIsBinary(t *testing.T) {
	v := bytes.Repeat([]byte("a"), 9000)
	if IsBinary(v) || IsBinary(nil) {
		t.Fatal("text reported binary")
	}
	v[7999] = 0
	if !IsBinary(v) {
		t.Fatal("NUL at 7999 not binary")
	}
	v[7999], v[8000] = 'a', 0
	if IsBinary(v) {
		t.Fatal("NUL at 8000 should not count")
	}
}

func m3(t *testing.T, s core.Strategy, base, target, draft string) (string, bool, []core.Hunk) {
	t.Helper()
	out, ok, hunks, err := Merger{}.Merge3(s, []byte(base), []byte(target), []byte(draft))
	if err != nil {
		t.Fatal(err)
	}
	return string(out), ok, hunks
}

func TestMergerTrivial(t *testing.T) {
	for _, s := range []core.Strategy{core.StrategyText, core.StrategyAppend, core.StrategyNone} {
		if out, ok, _ := m3(t, s, "a\n", "a\n", "b\n"); !ok || out != "b\n" {
			t.Fatalf("%d: target==base: %q %v", s, out, ok)
		}
		if out, ok, _ := m3(t, s, "a\n", "b\n", "a\n"); !ok || out != "b\n" {
			t.Fatalf("%d: draft==base: %q %v", s, out, ok)
		}
		if out, ok, _ := m3(t, s, "a\n", "c\n", "c\n"); !ok || out != "c\n" {
			t.Fatalf("%d: same change: %q %v", s, out, ok)
		}
	}
}

func TestMergerUnknownStrategy(t *testing.T) {
	for _, sides := range [][3]string{{"a\n", "a\n", "b\n"}, {"a\n", "b\n", "c\n"}} {
		if _, _, _, err := (Merger{}).Merge3(core.Strategy(99), []byte(sides[0]), []byte(sides[1]), []byte(sides[2])); err == nil {
			t.Fatalf("%q: unknown strategy accepted", sides)
		}
	}
}

func TestMergerText(t *testing.T) {
	out, ok, _ := m3(t, core.StrategyText, "a\nb\nc\n", "A\nb\nc\n", "a\nb\nC\n")
	if !ok || out != "A\nb\nC\n" {
		t.Fatalf("clean merge: %q %v", out, ok)
	}
	// Same line changed differently: one hunk, 1-based inclusive lines.
	_, ok, hunks := m3(t, core.StrategyText, "a\nb\nc\n", "a\nT\nc\n", "a\nD\nc\n")
	if ok || len(hunks) != 1 {
		t.Fatalf("want one conflict hunk, got ok=%v %+v", ok, hunks)
	}
	h := hunks[0]
	want := core.Hunk{
		BaseLines: core.LineRange{From: 2, To: 2}, TargetLines: core.LineRange{From: 2, To: 2},
		DraftLines: core.LineRange{From: 2, To: 2}, Base: "b\n", Target: "T\n", Draft: "D\n",
	}
	if h != want {
		t.Fatalf("hunk = %+v\nwant   %+v", h, want)
	}
	// Both add different content to an empty base: empty base range.
	_, ok, hunks = m3(t, core.StrategyText, "", "x\n", "y\n")
	if ok || len(hunks) != 1 || hunks[0].BaseLines != (core.LineRange{From: 1, To: 0}) {
		t.Fatalf("add/add: ok=%v %+v", ok, hunks)
	}
}

func TestMergerTruncatesLongHunks(t *testing.T) {
	long := strings.Repeat("x", HunkTextLimit) + "\n"
	_, ok, hunks := m3(t, core.StrategyText, "a\n", long, "b\n")
	if ok || len(hunks) != 1 || !hunks[0].Truncated || hunks[0].Target != "" {
		t.Fatalf("want one truncated hunk, got ok=%v %+v", ok, hunks)
	}
	if hunks[0].TargetLines != (core.LineRange{From: 1, To: 1}) {
		t.Fatalf("line ranges must survive truncation: %+v", hunks[0])
	}
}

func TestMergerBinaryAndNone(t *testing.T) {
	if _, ok, hunks := m3(t, core.StrategyText, "a\x00\n", "b\x00\n", "c\x00\n"); ok || hunks != nil {
		t.Fatalf("binary: ok=%v hunks=%v", ok, hunks)
	}
	if _, ok, hunks := m3(t, core.StrategyNone, "a\nb\nc\n", "A\nb\nc\n", "a\nb\nC\n"); ok || hunks != nil {
		t.Fatalf("none must not merge: ok=%v hunks=%v", ok, hunks)
	}
	if _, _, _, err := (Merger{}).Merge3(core.Strategy(99), []byte("a"), []byte("b"), []byte("c")); err == nil {
		t.Fatal("unknown strategy should fail")
	}
}

func TestMergerAppend(t *testing.T) {
	// Both appended a line: both kept, target (main) first.
	out, ok, _ := m3(t, core.StrategyAppend, "# log\n- a\n", "# log\n- a\n- t\n", "# log\n- a\n- d\n")
	if !ok || out != "# log\n- a\n- t\n- d\n" {
		t.Fatalf("append: %q %v", out, ok)
	}
	// The same appends conflict under text: both are insertions at the end.
	if _, ok, _ := m3(t, core.StrategyText, "# log\n- a\n", "# log\n- a\n- t\n", "# log\n- a\n- d\n"); ok {
		t.Fatal("text strategy should conflict on two appends at the end")
	}
	// Target's addition lacks a final newline: one is added.
	out, ok, _ = m3(t, core.StrategyAppend, "a\n", "a\nt", "a\nd\n")
	if !ok || out != "a\nt\nd\n" {
		t.Fatalf("append without newline: %q %v", out, ok)
	}
	// Empty base.
	out, ok, _ = m3(t, core.StrategyAppend, "", "t\n", "d\n")
	if !ok || out != "t\nd\n" {
		t.Fatalf("append to empty: %q %v", out, ok)
	}
	// The draft already has main's addition, then more: kept once.
	out, ok, _ = m3(t, core.StrategyAppend, "a\n", "a\nt\n", "a\nt\nd\n")
	if !ok || out != "a\nt\nd\n" {
		t.Fatalf("append with main's addition in the draft: %q %v", out, ok)
	}
	// ... only on whole lines: a partial line of main's is not swallowed.
	out, ok, _ = m3(t, core.StrategyAppend, "a\n", "a\nt", "a\ntd\n")
	if !ok || out != "a\nt\ntd\n" {
		t.Fatalf("append with a partial line: %q %v", out, ok)
	}
	// Base not ending in a newline: not append-only, falls back to text.
	if _, ok, _ := m3(t, core.StrategyAppend, "a", "a t\n", "a d\n"); ok {
		t.Fatal("unterminated base should fall back to text and conflict")
	}
	// Binary or oversized sides are a whole-file conflict, appends or not.
	if _, ok, hunks := m3(t, core.StrategyAppend, "a\n", "a\nt\x00\n", "a\nd\n"); ok || hunks != nil {
		t.Fatalf("binary append merged: %v %v", ok, hunks)
	}
	big := strings.Repeat("x\n", MaxTextBytes/2)
	if _, ok, hunks := m3(t, core.StrategyAppend, big, big+"t\n", big+"d\n"); ok || hunks != nil {
		t.Fatalf("oversized append merged: %v %v", ok, hunks)
	}
	// Not append-only (draft edited an old line): falls back to text and merges.
	out, ok, _ = m3(t, core.StrategyAppend, "a\nb\nc\n", "a\nb\nc\nt\n", "A\nb\nc\n")
	if !ok || out != "A\nb\nc\nt\n" {
		t.Fatalf("append fallback: %q %v", out, ok)
	}
}

// Properties from line-diff3-v1 section 6, on random small inputs.
func TestMerge3Properties(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	alphabet := []string{"a\n", "b\n", "c\n", "a\r\n", "z"}
	gen := func() []byte {
		var b bytes.Buffer
		n := r.Intn(7)
		for i := 0; i < n; i++ {
			w := alphabet[r.Intn(len(alphabet))]
			if w == "z" && i != n-1 {
				w = "c\n"
			}
			b.WriteString(w)
		}
		return b.Bytes()
	}
	for i := 0; i < 5000; i++ {
		base, o, th := gen(), gen(), gen()
		if res, _ := Merge3(base, base, th); !res.Clean || !bytes.Equal(res.Merged, th) {
			t.Fatalf("ours==base must give theirs: %q %q -> %+v", base, th, res)
		}
		if res, _ := Merge3(base, o, o); !res.Clean || !bytes.Equal(res.Merged, o) {
			t.Fatalf("ours==theirs must give ours: %q %q -> %+v", base, o, res)
		}
		a, _ := Merge3(base, o, th)
		b, _ := Merge3(base, th, o)
		if a.Clean != b.Clean || !bytes.Equal(a.Merged, b.Merged) || len(a.Conflicts) != len(b.Conflicts) {
			t.Fatalf("not symmetric: %q %q %q\n%+v\n%+v", base, o, th, a, b)
		}
		for j := range a.Conflicts {
			x, y := a.Conflicts[j], b.Conflicts[j]
			if x.Base != y.Base || x.Ours != y.Theirs || x.Theirs != y.Ours {
				t.Fatalf("conflict ranges not mirrored: %+v %+v", x, y)
			}
		}
		// Edit scripts reproduce b from a.
		al, bl := SplitLines(base), SplitLines(o)
		edits, _ := Myers(al, bl)
		var rebuilt [][]byte
		for _, e := range edits {
			switch e.Op {
			case OpEqual:
				rebuilt = append(rebuilt, al[e.A:e.A+e.Len]...)
			case OpInsert:
				rebuilt = append(rebuilt, bl[e.B:e.B+e.Len]...)
			}
		}
		if !bytes.Equal(bytes.Join(rebuilt, nil), o) {
			t.Fatalf("edit script does not rebuild: %q -> %q", base, o)
		}
	}
}

func TestMyersGivesUpPastLimit(t *testing.T) {
	var a, b [][]byte
	for i := 0; i < MaxEditDistance; i++ {
		a = append(a, []byte("a\n"))
		b = append(b, []byte("b\n"))
	}
	if _, ok := Myers(a, b); ok {
		t.Fatal("want Myers to give up past MaxEditDistance")
	}
	if _, err := Merge3(bytes.Join(a, nil), bytes.Join(b, nil), []byte("c\n")); err != ErrTooLarge {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
	_, ok, hunks := m3(t, core.StrategyText, string(bytes.Join(a, nil)), string(bytes.Join(b, nil)), "c\n")
	if ok || hunks != nil {
		t.Fatal("Merger should report a whole-file conflict")
	}
}
