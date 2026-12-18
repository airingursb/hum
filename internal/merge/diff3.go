package merge

import "github.com/airingursb/hum/internal/core"

// HunkTextLimit is the most bytes of hunk text (base + target + draft) sent
// inline. Larger hunks carry only line ranges and Truncated = true; agents read
// the lines themselves (7.5, 8.1).
const HunkTextLimit = 64 << 10

// textResult is the outcome of a line-based three-way merge.
type textResult struct {
	merged []byte
	hunks  []core.Hunk // non-empty iff the merge conflicts
}

// merge3Lines is diff3 over lines. It splits the three files into stable
// lines (a base line matched in both target and draft) and the chunks
// between them. A chunk changed on one side only takes that side; a chunk
// changed identically on both sides takes it once; any other chunk is a
// conflict. Changes on adjacent lines therefore conflict (as in git): only
// an unchanged base line between two changes keeps them apart.
func merge3Lines(base, target, draft []byte) textResult {
	bl, tl, dl := splitLines(base), splitLines(target), splitLines(draft)
	in := newInterner()
	b, t, d := in.intern(bl), in.intern(tl), in.intern(dl)
	mt := matchLines(b, t)
	md := matchLines(b, d)

	var res textResult
	out := make([]byte, 0, max(len(target), len(draft)))
	emit := func(lines [][]byte) {
		for _, l := range lines {
			out = append(out, l...)
		}
	}

	o, x, y := 0, 0, 0 // next unconsumed line of base, target, draft
	for {
		// Stable lines at the current position are copied through.
		for o < len(b) && mt[o] == x && md[o] == y {
			out = append(out, bl[o]...)
			o, x, y = o+1, x+1, y+1
		}
		// Find the next stable line; the chunk ends just before it.
		next := o
		for next < len(b) && (mt[next] < 0 || md[next] < 0) {
			next++
		}
		ox, oy := len(t), len(d)
		if next < len(b) {
			ox, oy = mt[next], md[next]
		}
		if o == next && x == ox && y == oy {
			break // nothing left, or only a stable line, handled above
		}
		bc, tc, dc := b[o:next], t[x:ox], d[y:oy]
		switch {
		case equalIDs(tc, bc):
			emit(dl[y:oy])
		case equalIDs(dc, bc):
			emit(tl[x:ox])
		case equalIDs(tc, dc):
			emit(tl[x:ox])
		default:
			res.hunks = append(res.hunks, makeHunk(bl, tl, dl, o, next, x, ox, y, oy))
		}
		o, x, y = next, ox, oy
		if o == len(b) && x == len(t) && y == len(d) {
			break
		}
	}
	if len(res.hunks) == 0 {
		res.merged = out
	}
	return res
}

func equalIDs(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// lineRange turns the half-open 0-based line range [lo, hi) into the 1-based
// inclusive core.LineRange. An empty range is From = lo+1, To = lo: the gap
// sits before line From (after line To). At the start of a file that is
// {1, 0}; in a hunk To = 0 never means "to end of file".
func lineRange(lo, hi int) core.LineRange {
	return core.LineRange{From: lo + 1, To: hi}
}

func makeHunk(bl, tl, dl [][]byte, o, o2, x, x2, y, y2 int) core.Hunk {
	h := core.Hunk{
		BaseLines:   lineRange(o, o2),
		TargetLines: lineRange(x, x2),
		DraftLines:  lineRange(y, y2),
	}
	size := 0
	for _, s := range [][][]byte{bl[o:o2], tl[x:x2], dl[y:y2]} {
		for _, l := range s {
			size += len(l)
		}
	}
	if size > HunkTextLimit {
		h.Truncated = true
		return h
	}
	h.Base = joinLines(bl[o:o2])
	h.Target = joinLines(tl[x:x2])
	h.Draft = joinLines(dl[y:y2])
	return h
}

func joinLines(lines [][]byte) string {
	n := 0
	for _, l := range lines {
		n += len(l)
	}
	buf := make([]byte, 0, n)
	for _, l := range lines {
		buf = append(buf, l...)
	}
	return string(buf)
}
