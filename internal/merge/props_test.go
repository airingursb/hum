package merge

import (
	"bytes"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

var allStrategies = []core.Strategy{
	core.StrategyText, core.StrategyAppend, core.StrategyNone,
	core.StrategyRegenerate, core.StrategyJSON, core.StrategyAST,
}

// randText returns n lines drawn from an alphabet of size alpha, so lines
// repeat and the matcher has choices to make. With noEOL the last newline is
// dropped. CRLF lines are mixed in now and then.
func randText(r *rand.Rand, n, alpha int, noEOL bool) []byte {
	var b bytes.Buffer
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "l%d", r.Intn(alpha))
		if r.Intn(10) == 0 {
			b.WriteByte('\r')
		}
		b.WriteByte('\n')
	}
	out := b.Bytes()
	if noEOL && len(out) > 0 {
		out = out[:len(out)-1]
	}
	return out
}

// randEdit changes a few random lines of in: replace, insert or delete.
func randEdit(r *rand.Rand, in []byte, alpha int) []byte {
	lines := splitLines(in)
	for k := 1 + r.Intn(3); k > 0; k-- {
		p := r.Intn(len(lines) + 1)
		nl := []byte(fmt.Sprintf("e%d\n", r.Intn(alpha)))
		switch r.Intn(3) {
		case 0:
			lines = append(lines[:p], append([][]byte{nl}, lines[p:]...)...)
		case 1:
			if p < len(lines) {
				lines = append(lines[:p], lines[p+1:]...)
			}
		default:
			if p < len(lines) {
				lines[p] = nl
			}
		}
	}
	return []byte(joinLines(lines))
}

func TestPropertyOneSideUnchanged(t *testing.T) {
	r := rand.New(rand.NewSource(10))
	for i := 0; i < 2000; i++ {
		base := randText(r, r.Intn(15), 4, r.Intn(4) == 0)
		x := randEdit(r, base, 4)
		for _, s := range allStrategies {
			got, ok, _, err := Merger{}.Merge3(s, base, x, base)
			if err != nil || !ok || !bytes.Equal(got, x) {
				t.Fatalf("Merge3(%d, base, x, base) = %q %v %v, want x %q (base %q)", s, got, ok, err, x, base)
			}
			got, ok, _, _ = Merger{}.Merge3(s, base, base, x)
			if !ok || !bytes.Equal(got, x) {
				t.Fatalf("Merge3(%d, base, base, x) = %q %v, want x %q", s, got, ok, x)
			}
		}
		// The diff3 core reaches the same answer without the shortcuts.
		if res := merge3Lines(base, x, base); len(res.hunks) != 0 || !bytes.Equal(res.merged, x) {
			t.Fatalf("merge3Lines(base, x, base) = %q %+v, want %q (base %q)", res.merged, res.hunks, x, base)
		}
		if res := merge3Lines(base, base, x); len(res.hunks) != 0 || !bytes.Equal(res.merged, x) {
			t.Fatalf("merge3Lines(base, base, x) = %q %+v, want %q", res.merged, res.hunks, x)
		}
	}
}

func TestPropertyIdempotentWhenSidesAgree(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	for i := 0; i < 2000; i++ {
		base := randText(r, r.Intn(15), 4, r.Intn(4) == 0)
		x := randEdit(r, base, 4)
		for _, s := range allStrategies {
			got, ok, _, _ := Merger{}.Merge3(s, base, x, x)
			if !ok || !bytes.Equal(got, x) {
				t.Fatalf("Merge3(%d, base, x, x) = %q %v, want %q", s, got, ok, x)
			}
		}
		if res := merge3Lines(base, x, x); len(res.hunks) != 0 || !bytes.Equal(res.merged, x) {
			t.Fatalf("merge3Lines(base, x, x) = %q %+v, want %q (base %q)", res.merged, res.hunks, x, base)
		}
	}
}

func TestPropertySymmetry(t *testing.T) {
	r := rand.New(rand.NewSource(12))
	for i := 0; i < 3000; i++ {
		base := randText(r, r.Intn(20), 5, r.Intn(4) == 0)
		x, y := randEdit(r, base, 5), randEdit(r, base, 5)
		for _, s := range allStrategies {
			m1, ok1, h1, _ := Merger{}.Merge3(s, base, x, y)
			m2, ok2, h2, _ := Merger{}.Merge3(s, base, y, x)
			if ok1 != ok2 {
				t.Fatalf("strategy %d: conflict not symmetric: %v vs %v\nbase %q\nx %q\ny %q", s, ok1, ok2, base, x, y)
			}
			if ok1 && s != core.StrategyAppend && !bytes.Equal(m1, m2) {
				t.Fatalf("strategy %d: clean result depends on side order: %q vs %q", s, m1, m2)
			}
			if len(h1) != len(h2) {
				t.Fatalf("strategy %d: %d hunks vs %d swapped", s, len(h1), len(h2))
			}
			for k := range h1 {
				a, b := h1[k], h2[k]
				if a.BaseLines != b.BaseLines || a.TargetLines != b.DraftLines || a.DraftLines != b.TargetLines ||
					a.Base != b.Base || a.Target != b.Draft || a.Draft != b.Target {
					t.Fatalf("strategy %d: hunk %d not mirrored:\n%+v\n%+v", s, k, a, b)
				}
			}
			checkHunks(t, string(base), string(x), string(y), h1)
		}
	}
}

func TestPropertyDeterministic(t *testing.T) {
	r := rand.New(rand.NewSource(13))
	for i := 0; i < 500; i++ {
		base := randText(r, r.Intn(30), 3, false)
		x, y := randEdit(r, base, 3), randEdit(r, base, 3)
		m1, ok1, h1, _ := Merger{}.Merge3(text, base, x, y)
		for j := 0; j < 3; j++ {
			m2, ok2, h2, _ := Merger{}.Merge3(text, base, x, y)
			if ok1 != ok2 || !bytes.Equal(m1, m2) || !reflect.DeepEqual(h1, h2) {
				t.Fatal("Merge3 is not deterministic")
			}
		}
	}
}

// TestPropertySeparatedEditsMerge builds edits that are kept apart by at least
// one untouched base line, on files whose lines are all distinct. diff3 must
// then merge cleanly to exactly "both edits applied".
func TestPropertySeparatedEditsMerge(t *testing.T) {
	r := rand.New(rand.NewSource(14))
	for iter := 0; iter < 3000; iter++ {
		n := r.Intn(25)
		base := make([]string, n)
		for i := range base {
			base[i] = fmt.Sprintf("b%d", i)
		}
		type region struct {
			s, e  int // replaced base lines [s, e)
			repl  []string
			draft bool
		}
		var regions []region
		pos := 0
		for pos <= n {
			pos += r.Intn(3)
			if pos > n {
				break
			}
			e := pos + r.Intn(3)
			if e > n {
				e = n
			}
			k := r.Intn(3)
			if e == pos && k == 0 {
				k = 1 // a pure insertion adds at least one line
			}
			repl := make([]string, k)
			for j := range repl {
				repl[j] = fmt.Sprintf("n%d_%d", len(regions), j)
			}
			regions = append(regions, region{s: pos, e: e, repl: repl, draft: r.Intn(2) == 0})
			pos = e + 1 // keep one untouched line before the next region
		}
		apply := func(target, draft bool) string {
			var out []string
			i := 0
			for _, rg := range regions {
				out = append(out, base[i:rg.s]...)
				if (rg.draft && draft) || (!rg.draft && target) {
					out = append(out, rg.repl...)
				} else {
					out = append(out, base[rg.s:rg.e]...)
				}
				i = rg.e
			}
			out = append(out, base[i:]...)
			if len(out) == 0 {
				return ""
			}
			return ls(out...)
		}
		b := ""
		if n > 0 {
			b = ls(base...)
		}
		tgt, drf, want := apply(true, false), apply(false, true), apply(true, true)
		got, ok, hunks, _ := Merger{}.Merge3(text, []byte(b), []byte(tgt), []byte(drf))
		if !ok || string(got) != want {
			t.Fatalf("iter %d: separated edits did not merge\nbase   %q\ntarget %q\ndraft  %q\ngot    %q ok=%v hunks=%+v\nwant   %q",
				iter, b, tgt, drf, got, ok, hunks, want)
		}
	}
}

func TestPropertyOverlappingEditsConflict(t *testing.T) {
	// Each side replaces the same middle line with a different new line.
	r := rand.New(rand.NewSource(15))
	for iter := 0; iter < 1000; iter++ {
		n := 1 + r.Intn(20)
		lines := make([]string, n)
		for i := range lines {
			lines[i] = fmt.Sprintf("b%d", i)
		}
		p := r.Intn(n)
		t1 := append([]string(nil), lines...)
		d1 := append([]string(nil), lines...)
		t1[p], d1[p] = "target", "draft"
		_, ok, hunks, _ := Merger{}.Merge3(text, []byte(ls(lines...)), []byte(ls(t1...)), []byte(ls(d1...)))
		if ok || len(hunks) != 1 || hunks[0].BaseLines != lr(p+1, p+1) {
			t.Fatalf("n=%d p=%d: ok=%v hunks=%+v", n, p, ok, hunks)
		}
	}
}

func TestPropertyAppend(t *testing.T) {
	r := rand.New(rand.NewSource(16))
	for iter := 0; iter < 2000; iter++ {
		base := randText(r, r.Intn(6), 50, false)
		x := randText(r, 1+r.Intn(4), 50, r.Intn(3) == 0)
		y := randText(r, 1+r.Intn(4), 50, r.Intn(3) == 0)
		if bytes.Equal(x, y) {
			continue
		}
		tgt := append(clone(base), x...)
		drf := append(clone(base), y...)
		got, ok, _, _ := Merger{}.Merge3(core.StrategyAppend, base, tgt, drf)
		want := append(clone(base), x...)
		if x[len(x)-1] != '\n' {
			want = append(want, '\n')
		}
		want = append(want, y...)
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("append: got %q ok=%v, want %q", got, ok, want)
		}
		// Every appended line survives (acceptance 20).
		for _, l := range append(splitLines(x), splitLines(y)...) {
			if !bytes.Contains(got, bytes.TrimSuffix(l, []byte("\n"))) {
				t.Fatalf("line %q lost", l)
			}
		}
	}
}

func TestManyAppendersKeepEveryLine(t *testing.T) {
	// A small model of acceptance 20: many writers append to one file, each
	// based on whatever main was when they started; merging in any order keeps
	// every line exactly once.
	r := rand.New(rand.NewSource(17))
	main := []byte("# timeline\n")
	snapshots := [][]byte{main}
	var all []string
	for w := 0; w < 300; w++ {
		base := snapshots[r.Intn(len(snapshots))]
		line := fmt.Sprintf("- writer %d did thing %d\n", w, r.Intn(1000))
		all = append(all, line)
		draft := append(clone(base), line...)
		// The draft is merged against the current main.
		merged, ok, _, err := Merger{}.Merge3(core.StrategyAppend, base, main, draft)
		if err != nil || !ok {
			t.Fatalf("writer %d: append conflict", w)
		}
		main = merged
		snapshots = append(snapshots, main)
	}
	for _, l := range all {
		if c := strings.Count(string(main), l); c != 1 {
			t.Fatalf("line %q appears %d times", l, c)
		}
	}
}

func BenchmarkMerge3LargeFile(b *testing.B) {
	r := rand.New(rand.NewSource(20))
	base := randText(r, 20000, 5000, false)
	x, y := randEdit(r, base, 5000), randEdit(r, base, 5000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		Merger{}.Merge3(text, base, x, y)
	}
}
