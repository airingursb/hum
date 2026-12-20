package merge

import (
	"flag"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"sort"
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

var propertyWords = []string{
	"ash\n", "birch\n", "fir\n", "oak\n", "pine\n",
	"alder\n", "aspen\n", "beech\n", "cherry\n", "cypress\n",
	"dogwood\n", "ebony\n", "hemlock\n", "holly\n", "larch\n",
	"laurel\n", "maple\n", "poplar\n", "redwood\n", "spruce\n",
	"sycamore\n", "teak\n", "walnut\n", "willow\n", "yew\n",
}

func propertyBase(r *rand.Rand) []string {
	lines := make([]string, 10+r.Intn(191))
	for i := range lines {
		lines[i] = propertyWords[r.Intn(len(propertyWords))]
	}
	// Explicitly guarantee a repeated line even if the vocabulary changes.
	lines[len(lines)-1] = lines[0]
	return lines
}

func propertyMutate(r *rand.Rand, base []string, side string) []string {
	lines := append([]string(nil), base...)
	for edit, count := 0, 1+r.Intn(8); edit < count; edit++ {
		position := r.Intn(len(lines) + 1)
		// Retain repeated lines, but make unique LCS alignments frequent
		// enough to exercise the random disjoint property in every batch.
		word := r.Intn(len(propertyWords) + 1)
		line := fmt.Sprintf("%s-%d\n", side, edit)
		if word < len(propertyWords) {
			line = propertyWords[word]
		}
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
	if strategy == core.StrategyText {
		// Exercise diff3 itself as well: the Merger shortcuts can otherwise
		// hide engine bugs in unchanged-side and identical-side properties.
		propertyExpectEngine(t, c, property, want)
	}
}

func propertyExpectEngine(t *testing.T, c propertyCase, property, want string) {
	t.Helper()
	// Match mergeText's mapping: ours = draft, theirs = target.
	res, err := Merge3([]byte(c.base), []byte(c.draft), []byte(c.target))
	if err != nil || !res.Clean || len(res.Conflicts) != 0 || string(res.Merged) != want {
		c.fail(t, property+" (diff3 engine)", "clean=true, no conflicts, content="+want,
			fmt.Sprintf("err=%v clean=%v conflicts=%+v content=%s", err, res.Clean, res.Conflicts, res.Merged))
	}
}

type propertyStats struct {
	clean, conflicts, disjoint, ineligible, commonDeleted int
}

func TestMergerProperties(t *testing.T) {
	seed := propertySeed(t)
	r := rand.New(rand.NewSource(seed))
	count := 2000
	if testing.Short() {
		count = 200
	}
	var random, directed propertyStats
	var randomTotal, directedCommonEdits int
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
			randomTotal++
			// Eligibility depends only on the reference diffs, never on ok.
			if propertyPreservesDisjoint(t, c, out, ok) {
				random.disjoint++
			} else {
				random.ineligible++
			}
			if ok {
				random.clean++
				random.commonDeleted += propertyCheckCommonDeletes(t, c, out)
			} else {
				random.conflicts++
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
			if !propertyPreservesDisjoint(t, separate, merged, mergedOK) {
				separate.fail(t, "directed disjoint edits", "clean merge with independently verified disjoint edits", merged)
			}
			directed.disjoint++
			directed.clean++

			// Both delete the unique cedar line, alongside far-apart inserts.
			deleted := append([]string(nil), anchored[:left]...)
			deleted = append(deleted, anchored[left+1:]...)
			shared := propertyCase{seed, i, separate.base,
				targetExtra + strings.Join(deleted, ""), strings.Join(deleted, "") + draftExtra}
			merged, mergedOK, _ = propertyCheckText(t, shared)
			if !mergedOK {
				shared.fail(t, "shared deletion with disjoint inserts", "clean merge", "conflict")
			}
			directed.commonDeleted += propertyCheckCommonDeletes(t, shared, merged)
			directed.clean++

			// Share a local replacement or insertion, while distinct distant
			// inserts keep the whole sides unequal and bypass every shortcut.
			common := append([]string(nil), anchored...)
			if i%2 == 0 {
				common[left] = "shared-change\n"
			} else {
				common = append(common, "")
				copy(common[left+1:], common[left:])
				common[left] = "shared-change\n"
			}
			commonText := strings.Join(common, "")
			sharedEdit := propertyCase{seed, i, separate.base, targetExtra + commonText, commonText + draftExtra}
			if sharedEdit.target == sharedEdit.base || sharedEdit.draft == sharedEdit.base || sharedEdit.target == sharedEdit.draft {
				sharedEdit.fail(t, "shared edit bypasses shortcuts", "three different inputs", "shortcut input")
			}
			propertyExpect(t, sharedEdit, core.StrategyText, "shared local edit appears once", targetExtra+commonText+draftExtra)
			directedCommonEdits++
			directed.clean++

			// Force a genuine conflict instead of relying on its probability.
			target, draft = append([]string(nil), anchored...), append([]string(nil), anchored...)
			target[left], draft[left] = "target-conflict\n", "draft-conflict\n"
			clash := propertyCase{seed, i, separate.base, strings.Join(target, ""), strings.Join(draft, "")}
			if merged, mergedOK, _ = propertyCheckText(t, clash); mergedOK {
				clash.fail(t, "different replacements of the same unique line", "conflict", merged)
			}
			directed.conflicts++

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
	t.Logf("seed=%d random_total=%d random_clean=%d random_conflicts=%d random_disjoint_success=%d random_ineligible=%d random_common_deleted_values=%d",
		seed, randomTotal, random.clean, random.conflicts, random.disjoint, random.ineligible, random.commonDeleted)
	t.Logf("seed=%d directed_clean=%d directed_conflicts=%d directed_disjoint_success=%d directed_common_edits=%d directed_common_deleted_values=%d",
		seed, directed.clean, directed.conflicts, directed.disjoint, directedCommonEdits, directed.commonDeleted)
	// Gate complete batches, not filtered single-case reproductions: require
	// 100/2000, or 10/200 in short mode, independent random successes.
	if minimum := (count + 19) / 20; randomTotal == count && random.disjoint < minimum {
		t.Fatalf("seed=%d random disjoint successes=%d/%d; need >=%d (5%%); adjust the generator (e.g. expand the vocabulary to 20-50 words to reduce repeated-line LCS ambiguity)",
			seed, random.disjoint, randomTotal, minimum)
	}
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

// propertyDisjointText applies both independent diffs at their base positions.
// It never consults the production diff or the merge result.
func propertyDisjointText(c propertyCase) (string, bool) {
	base := propertyLines(c.base)
	target, targetCertain := propertyDiff(base, propertyLines(c.target))
	draft, draftCertain := propertyDiff(base, propertyLines(c.draft))
	if !targetCertain || !draftCertain || !propertyDisjoint(target, draft) {
		return "", false
	}
	edits := append(target, draft...)
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	var want strings.Builder
	position := 0
	for _, e := range edits {
		want.WriteString(strings.Join(base[position:e.start], ""))
		want.WriteString(strings.Join(e.added, ""))
		position = e.end
	}
	want.WriteString(strings.Join(base[position:], ""))
	return want.String(), true
}

func propertyPreservesDisjoint(t *testing.T, c propertyCase, out string, ok bool) bool {
	t.Helper()
	want, eligible := propertyDisjointText(c)
	if !eligible {
		return false
	}
	if !ok || out != want {
		c.fail(t, "certain disjoint edits merge to exact text", "ok=true content="+want, fmt.Sprintf("ok=%v content=%s", ok, out))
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

func TestMergePropertyDisjointText(t *testing.T) {
	for _, tc := range []struct {
		name, base, target, draft, want string
		eligible                        bool
	}{
		{"ordered replacements", "a\nb\nc\nd\ne\n", "a\nx\nc\nd\ne\n", "a\nb\nc\ny\ne\n", "a\nx\nc\ny\ne\n", true},
		{"inserts around repeated lines", "a\na\n", "x\na\na\n", "a\na\ny\n", "x\na\na\ny\n", true},
		{"delete and insert", "a\nb\nc\nd\ne\n", "a\nc\nd\ne\n", "a\nb\nc\nd\nx\ne\n", "a\nc\nd\nx\ne\n", true},
		{"unterminated replacement", "a\nb\nc", "x\nb\nc", "a\nb\ny", "x\nb\ny", true},
		{"one side unchanged", "a\nb\n", "a\nb\n", "a\nx\n", "a\nx\n", true},
		{"both unchanged", "a\na\n", "a\na\n", "a\na\n", "a\na\n", true},
		{"same insertion point", "a\n", "x\na\n", "y\na\n", "", false},
		{"touching replacements", "a\nb\nc\n", "x\nb\nc\n", "a\ny\nc\n", "", false},
		{"ambiguous deletion", "a\na\nb\n", "a\nb\n", "a\na\nb\nx\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := propertyCase{base: tc.base, target: tc.target, draft: tc.draft}
			for _, swapped := range []bool{false, true} {
				if swapped {
					c.target, c.draft = c.draft, c.target
				}
				got, eligible := propertyDisjointText(c)
				if eligible != tc.eligible || got != tc.want {
					t.Fatalf("swapped=%v reference(%q, %q, %q) = %q eligible=%v; want %q eligible=%v",
						swapped, c.base, c.target, c.draft, got, eligible, tc.want, tc.eligible)
				}
			}
		})
	}
}

func TestMergerPropertyAppendFallback(t *testing.T) {
	for i, tc := range []struct {
		name, base, target, draft, want string
		clean                           bool
	}{
		{"target edits old line", "a\nb\nc\n", "x\nb\nc\n", "a\nb\nc\ny\n", "x\nb\nc\ny\n", true},
		{"draft edits old line", "a\nb\nc\n", "a\nb\nc\nx\n", "y\nb\nc\n", "y\nb\nc\nx\n", true},
		{"both edit old line", "a\nb\nc\n", "x\nb\nc\n", "y\nb\nc\n", "", false},
		// Byte prefixes alone do not make these line appends: the original
		// unterminated last line is edited by both sides, so diff3 conflicts.
		{"unterminated base with prefixes", "a\nb", "a\nb\nx\n", "a\nb\ny\n", "", false},
		{"unterminated base with disjoint edits", "a\nb\nc", "x\nb\nc", "a\nb\ny", "x\nb\ny", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := propertyCase{seed: propertySeed(t), index: i, base: tc.base, target: tc.target, draft: tc.draft}
			for _, swapped := range []bool{false, true} {
				if swapped {
					c.target, c.draft = c.draft, c.target
				}
				if c.target == c.base || c.draft == c.base || c.target == c.draft {
					t.Fatal("fallback fixture must bypass unchanged/identical shortcuts")
				}
				if out, ok := appendBoth([]byte(c.base), []byte(c.target), []byte(c.draft)); ok {
					t.Fatalf("appendBoth accepted fallback fixture: swapped=%v content=%q", swapped, out)
				}
				text, textOK, textHunks := propertyCheckText(t, c)
				if textOK != tc.clean || text != tc.want {
					t.Fatalf("text baseline: swapped=%v ok=%v content=%q hunks=%+v; want ok=%v content=%q",
						swapped, textOK, text, textHunks, tc.clean, tc.want)
				}
				out, ok, hunks := propertyMerge(t, c, core.StrategyAppend)
				if ok != textOK || out != text || !reflect.DeepEqual(hunks, textHunks) {
					t.Fatalf("append fallback: swapped=%v ok=%v content=%q hunks=%+v; text ok=%v content=%q hunks=%+v",
						swapped, ok, out, hunks, textOK, text, textHunks)
				}
			}
		})
	}
}
