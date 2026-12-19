package merge

import (
	"flag"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// A flag overrides the environment, including when its value is zero.
// Reproduce a case with:
// go test ./internal/merge -run 'TestMergerProperties/case_0042$' -merge.seed=81
var mergePropertySeed = flag.String("merge.seed", "", "merge property seed (overrides HUM_MERGE_SEED; default 81)")

func propertySeed(t *testing.T) int64 {
	t.Helper()
	s := *mergePropertySeed
	if s == "" {
		s = os.Getenv("HUM_MERGE_SEED")
	}
	if s == "" {
		return 81
	}
	seed, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("invalid merge seed %q: %v", s, err)
	}
	return seed
}

type propertyCase struct {
	seed                int64
	index               int
	base, target, draft string
}

func (c propertyCase) fail(t *testing.T, property, want, got string) {
	t.Helper()
	t.Fatalf("%s: seed=%d case=%d\nreproduce: go test -count=1 ./internal/merge -run 'TestMergerProperties/case_%04d$' -merge.seed=%d\nbase=%s\ntarget=%s\ndraft=%s\nwant=%s\ngot=%s",
		property, c.seed, c.index, c.index, c.seed, propertyReadable(c.base), propertyReadable(c.target), propertyReadable(c.draft), propertyReadable(want), propertyReadable(got))
}

func propertyReadable(s string) string {
	const limit = 4096
	if len(s) <= limit {
		return strconv.Quote(s)
	}
	return fmt.Sprintf("%q ... (%d bytes omitted) ... %q", s[:limit/2], len(s)-limit, s[len(s)-limit/2:])
}

func propertyBase(r *rand.Rand) []string {
	words := []string{"ash\n", "birch\n", "fir\n", "oak\n", "pine\n"}
	lines := make([]string, 10+r.Intn(191))
	for i := range lines {
		lines[i] = words[r.Intn(len(words))]
	}
	// Explicitly guarantee a repeated line even if the vocabulary changes.
	lines[len(lines)-1] = lines[0]
	return lines
}

func propertyMutate(r *rand.Rand, base []string, side string) []string {
	lines := append([]string(nil), base...)
	for edit, count := 0, 1+r.Intn(8); edit < count; edit++ {
		position := r.Intn(len(lines) + 1)
		// Mostly use the same small vocabulary, with some side-specific lines.
		words := []string{"ash\n", "birch\n", "fir\n", "oak\n", "pine\n", fmt.Sprintf("%s-%d\n", side, edit)}
		line := words[r.Intn(len(words))]
		switch r.Intn(3) {
		case 0:
			lines = append(lines, "")
			copy(lines[position+1:], lines[position:])
			lines[position] = line
		case 1:
			if position < len(lines) {
				end := min(len(lines), position+1+r.Intn(3))
				lines = append(lines[:position], lines[end:]...)
			}
		case 2:
			if position < len(lines) {
				lines[position] = line
			}
		}
	}
	return lines
}

func propertyAddedLines(r *rand.Rand, side string) string {
	var out strings.Builder
	for i, n := 0, 1+r.Intn(6); i < n; i++ {
		fmt.Fprintf(&out, "%s-add-%d\n", side, r.Intn(8))
	}
	return out.String()
}

func propertyMerge(t *testing.T, c propertyCase, strategy core.Strategy) (string, bool, []core.Hunk) {
	t.Helper()
	out, ok, hunks, err := (Merger{}).Merge3(strategy, []byte(c.base), []byte(c.target), []byte(c.draft))
	if err != nil {
		c.fail(t, "merge returns no error", "nil error", err.Error())
	}
	return string(out), ok, hunks
}

func propertyExpect(t *testing.T, c propertyCase, strategy core.Strategy, property, want string) {
	t.Helper()
	out, ok, hunks := propertyMerge(t, c, strategy)
	if !ok || out != want || len(hunks) != 0 {
		c.fail(t, property, "ok=true, no hunks, content="+want, fmt.Sprintf("ok=%v hunks=%+v content=%s", ok, hunks, out))
	}
}

func TestMergerProperties(t *testing.T) {
	seed := propertySeed(t)
	r := rand.New(rand.NewSource(seed))
	count := 2000
	if testing.Short() {
		count = 200
	}
	var clean, conflicts, disjoint, ambiguous, commonDeleted int
	for i := 0; i < count; i++ {
		base := propertyBase(r)
		c := propertyCase{seed: seed, index: i, base: strings.Join(base, ""),
			target: strings.Join(propertyMutate(r, base, "target"), ""),
			draft:  strings.Join(propertyMutate(r, base, "draft"), "")}
		// Generate before t.Run: selecting a single case consumes exactly the
		// same random stream as a complete run (also in -short mode).
		left, right := 1+r.Intn(len(base)/3), len(base)-2-r.Intn(len(base)/3)
		targetExtra, draftExtra := propertyAddedLines(r, "target"), propertyAddedLines(r, "draft")
		t.Run(fmt.Sprintf("case_%04d", i), func(t *testing.T) {
			unchanged := c
			unchanged.target = c.base
			propertyExpect(t, unchanged, core.StrategyText, "target unchanged", c.draft)
			unchanged = c
			unchanged.draft = c.base
			propertyExpect(t, unchanged, core.StrategyText, "draft unchanged", c.target)
			for _, same := range []string{c.target, c.draft} {
				identical := c
				identical.target, identical.draft = same, same
				propertyExpect(t, identical, core.StrategyText, "identical edits", same)
			}

			out, ok, _ := propertyCheckText(t, c)
			if ok {
				clean++
				if propertyPreservesDisjoint(t, c, out) {
					disjoint++
				} else {
					ambiguous++
				}
				commonDeleted += propertyCheckCommonDeletes(t, c, out)
			} else {
				conflicts++
			}

			// Every group also exercises a known disjoint mixed edit. Reserve
			// two words occurring once so deletion/replacement anchors are
			// unambiguous despite all the other repeated lines.
			anchored := append([]string(nil), base...)
			anchored[left], anchored[right] = "cedar\n", "elm\n"
			target, draft := append([]string(nil), anchored...), append([]string(nil), anchored...)
			if i%2 == 0 {
				target = append(target[:left], target[left+1:]...)
			} else {
				target[left] = "target-change\n"
			}
			draft[right] = "draft-change\n"
			target = append([]string{targetExtra}, target...)
			draft = append(draft, draftExtra)
			separate := propertyCase{seed, i, strings.Join(anchored, ""), strings.Join(target, ""), strings.Join(draft, "")}
			merged, mergedOK, _ := propertyCheckText(t, separate)
			if !mergedOK || !propertyPreservesDisjoint(t, separate, merged) {
				separate.fail(t, "directed disjoint edits", "clean merge with independently verified disjoint edits", merged)
			}
			disjoint++

			// Both delete the unique cedar line, alongside far-apart inserts.
			deleted := append([]string(nil), anchored[:left]...)
			deleted = append(deleted, anchored[left+1:]...)
			shared := propertyCase{seed, i, separate.base,
				targetExtra + strings.Join(deleted, ""), strings.Join(deleted, "") + draftExtra}
			merged, mergedOK, _ = propertyCheckText(t, shared)
			if !mergedOK {
				shared.fail(t, "shared deletion with disjoint inserts", "clean merge", "conflict")
			}
			commonDeleted += propertyCheckCommonDeletes(t, shared, merged)

			// Force a genuine conflict instead of relying on its probability.
			target, draft = append([]string(nil), anchored...), append([]string(nil), anchored...)
			target[left], draft[left] = "target-conflict\n", "draft-conflict\n"
			clash := propertyCase{seed, i, separate.base, strings.Join(target, ""), strings.Join(draft, "")}
			if merged, mergedOK, _ = propertyCheckText(t, clash); mergedOK {
				clash.fail(t, "different replacements of the same unique line", "conflict", merged)
			}
			conflicts++

			appendCase := propertyCase{seed, i, c.base, c.base + targetExtra, c.base + draftExtra}
			propertyExpect(t, appendCase, core.StrategyAppend, "append target before draft", c.base+targetExtra+draftExtra)
			appendCase.target, appendCase.draft = appendCase.draft, appendCase.target
			propertyExpect(t, appendCase, core.StrategyAppend, "append reversed order", c.base+draftExtra+targetExtra)
			// Equal suffixes use the identical-input shortcut, keeping one copy.
			appendCase.draft = appendCase.target
			propertyExpect(t, appendCase, core.StrategyAppend, "identical appends", appendCase.target)
			appendCase.target, appendCase.draft = c.base+strings.TrimSuffix(targetExtra, "\n"), c.base+draftExtra
			propertyExpect(t, appendCase, core.StrategyAppend, "append supplies target terminator", c.base+targetExtra+draftExtra)
		})
	}
	t.Logf("seed=%d groups=%d random_clean=%d conflicts_checked=%d disjoint_checked=%d random_preservation_ineligible=%d common_deleted_values_checked=%d",
		seed, count, clean, conflicts, disjoint, ambiguous, commonDeleted)
}

func propertyCheckText(t *testing.T, c propertyCase) (string, bool, []core.Hunk) {
	t.Helper()
	// Generated inputs are newline-terminated text, at most a few hundred
	// lines. Whole-file conflicts allowed by the size/binary limits cannot
	// apply here, so every rejection must provide at least one hunk.
	out, ok, hunks := propertyMerge(t, c, core.StrategyText)
	if !ok && (out != "" || len(hunks) == 0) {
		c.fail(t, "conflict is explicit", "empty result and at least one hunk", fmt.Sprintf("ok=%v content=%s hunks=%+v", ok, out, hunks))
	}
	if ok && len(hunks) != 0 {
		c.fail(t, "clean merge has no conflict hunks", "no hunks", fmt.Sprint(hunks))
	}
	swapped := c
	swapped.target, swapped.draft = c.draft, c.target
	reverse, reverseOK, reverseHunks := propertyMerge(t, swapped, core.StrategyText)
	// Text Merge3 promises byte-exact symmetry; this also checks line counts
	// and ordering, more strongly than a set of lines would.
	if ok != reverseOK || out != reverse {
		c.fail(t, "text symmetry", fmt.Sprintf("ok=%v content=%s", ok, out), fmt.Sprintf("swapped ok=%v content=%s", reverseOK, reverse))
	}
	if len(hunks) != len(reverseHunks) {
		c.fail(t, "symmetric conflict count", fmt.Sprint(hunks), fmt.Sprint(reverseHunks))
	}
	for i, h := range hunks {
		mirror := reverseHunks[i]
		mirror.Target, mirror.Draft = mirror.Draft, mirror.Target
		mirror.TargetLines, mirror.DraftLines = mirror.DraftLines, mirror.TargetLines
		if h != mirror {
			c.fail(t, "symmetric conflict ranges and text", fmt.Sprint(h), fmt.Sprint(mirror))
		}
	}
	return out, ok, hunks
}

// propertyLines is deliberately independent of the production SplitLines.
func propertyLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

type propertyEdit struct {
	start, end int // half-open base interval; insertion has start == end
	added      []string
}

// propertyDiff uses quadratic LCS, not Myers or production DiffLines.
// Only a unique set of matched line pairs can establish precise intervals.
// Enumerating all pairs belonging to any optimal LCS detects ambiguous
// repeated-line alignments; an arbitrary tie break could overstate certainty.
func propertyDiff(base, side []string) ([]propertyEdit, bool) {
	n, m := len(base), len(side)
	width := m + 1
	prefix, suffix := make([]int, (n+1)*width), make([]int, (n+1)*width)
	for i := 0; i < n; i++ {
		for j := 0; j < m; j++ {
			at := (i+1)*width + j + 1
			if base[i] == side[j] {
				prefix[at] = prefix[i*width+j] + 1
			} else {
				prefix[at] = max(prefix[i*width+j+1], prefix[(i+1)*width+j])
			}
		}
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			at := i*width + j
			if base[i] == side[j] {
				suffix[at] = suffix[(i+1)*width+j+1] + 1
			} else {
				suffix[at] = max(suffix[(i+1)*width+j], suffix[i*width+j+1])
			}
		}
	}
	type match struct{ base, side int }
	var matches []match
	length := suffix[0]
	for i := 0; i < n; i++ {
		for j := 0; j < m; j++ {
			if base[i] == side[j] && prefix[i*width+j]+1+suffix[(i+1)*width+j+1] == length {
				matches = append(matches, match{i, j})
				if len(matches) > length {
					return nil, false
				}
			}
		}
	}
	matches = append(matches, match{n, m})
	var edits []propertyEdit
	b, s := 0, 0
	for _, anchor := range matches {
		if b != anchor.base || s != anchor.side {
			var added []string
			if s < anchor.side {
				added = side[s:anchor.side]
			}
			edits = append(edits, propertyEdit{b, anchor.base, added})
		}
		b, s = anchor.base+1, anchor.side+1
	}
	return edits, true
}

func propertyDisjoint(a, b []propertyEdit) bool {
	for _, x := range a {
		for _, y := range b {
			// Be conservative: touching endpoints, including two insertions
			// at one point and an insertion at a deletion boundary, overlap
			// under the golden diff3 region convention.
			if x.start <= y.end && y.start <= x.end {
				return false
			}
		}
	}
	return true
}

func propertyCounts(lines []string) map[string]int {
	counts := make(map[string]int)
	for _, line := range lines {
		counts[line]++
	}
	return counts
}

func propertyPreservesDisjoint(t *testing.T, c propertyCase, out string) bool {
	t.Helper()
	base := propertyLines(c.base)
	target, targetCertain := propertyDiff(base, propertyLines(c.target))
	draft, draftCertain := propertyDiff(base, propertyLines(c.draft))
	if !targetCertain || !draftCertain || !propertyDisjoint(target, draft) {
		return false
	}
	want := propertyCounts(base)
	for _, edits := range [][]propertyEdit{target, draft} {
		for _, e := range edits {
			for _, line := range base[e.start:e.end] {
				want[line]--
			}
			for _, line := range e.added {
				want[line]++
			}
		}
	}
	for line, count := range want {
		if count == 0 {
			delete(want, line)
		}
	}
	got := propertyCounts(propertyLines(out))
	// Multiplicities keep repeated lines honest: a set would miss a lost
	// copy, and forbidding a deleted value would reject surviving copies.
	if !reflect.DeepEqual(want, got) {
		c.fail(t, "disjoint edits preserve line multiplicities", fmt.Sprint(want), fmt.Sprint(got)+" content="+out)
	}
	return true
}

func propertyCheckCommonDeletes(t *testing.T, c propertyCase, out string) int {
	t.Helper()
	target, draft, result := propertyCounts(propertyLines(c.target)), propertyCounts(propertyLines(c.draft)), propertyCounts(propertyLines(out))
	checked := 0
	for line := range propertyCounts(propertyLines(c.base)) {
		// Absence in both sides is certain even when repeated lines make
		// positional deletion ambiguous. Never ban a value retained or
		// reintroduced by either side. Shared deletion overlaps, so check
		// it separately from the strictly disjoint interval property.
		if target[line] == 0 && draft[line] == 0 {
			checked++
			if result[line] != 0 {
				c.fail(t, "both sides delete a line value", "absent line="+line, out)
			}
		}
	}
	return checked
}

func TestMergePropertyDiffCertainty(t *testing.T) {
	for _, tc := range []struct {
		name, base, side string
		certain          bool
		want             []propertyEdit
	}{
		{"repeated identity", "a\na\n", "a\na\n", true, nil},
		{"ambiguous deletion", "a\na\n", "a\n", false, nil},
		{"ambiguous insertion", "a\n", "a\na\n", false, nil},
		{"unique deletion", "a\nb\na\n", "a\na\n", true, []propertyEdit{{1, 2, nil}}},
		{"unique insertion", "a\na\n", "a\nb\na\n", true, []propertyEdit{{1, 1, []string{"b\n"}}}},
		{"replacement", "a\nb\na\n", "a\nx\na\n", true, []propertyEdit{{1, 2, []string{"x\n"}}}},
		{"delete all", "a\na\n", "", true, []propertyEdit{{0, 2, nil}}},
		{"insert into empty", "", "a\na\n", true, []propertyEdit{{0, 0, []string{"a\n", "a\n"}}}},
		{"unterminated replacement", "a\nb", "a\nb\n", true, []propertyEdit{{1, 2, []string{"b\n"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, certain := propertyDiff(propertyLines(tc.base), propertyLines(tc.side))
			if certain != tc.certain || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("diff(%q, %q) = %+v certain=%v; want %+v certain=%v", tc.base, tc.side, got, certain, tc.want, tc.certain)
			}
		})
	}
	for _, tc := range []struct {
		a, b     propertyEdit
		disjoint bool
	}{
		{propertyEdit{start: 1, end: 2}, propertyEdit{start: 3, end: 4}, true},
		{propertyEdit{start: 1, end: 2}, propertyEdit{start: 2, end: 3}, false},
		{propertyEdit{start: 1, end: 1}, propertyEdit{start: 1, end: 1}, false},
		{propertyEdit{start: 1, end: 3}, propertyEdit{start: 2, end: 2}, false},
	} {
		if got := propertyDisjoint([]propertyEdit{tc.a}, []propertyEdit{tc.b}); got != tc.disjoint {
			t.Errorf("disjoint(%+v, %+v) = %v, want %v", tc.a, tc.b, got, tc.disjoint)
		}
	}
}
