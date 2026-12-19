// Package merge implements hum's line-based diff and three-way merge
// (design 7.4, 7.5) and the append-only strategy.
//
// The text algorithm follows scion's line-diff3-v1 contract exactly (Myers
// forward greedy diff with a fixed tie-breaking rule, then diff3 regions), so
// results are byte-for-byte reproducible and match the 90 golden vectors in
// testdata/golden/diff (copied from CarterT27/scion, Apache-2.0).
//
// Everything here is pure: no database, no I/O.
package merge

import "bytes"

// SplitLines splits b into lines. Every '\n' ends a line and stays part of
// it; trailing bytes without '\n' form one last, unterminated line. No other
// byte is special ("\r\n" and "\n" lines differ). Empty input has no lines.
func SplitLines(b []byte) [][]byte {
	if len(b) == 0 {
		return nil
	}
	lines := make([][]byte, 0, bytes.Count(b, []byte{'\n'})+1)
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			lines = append(lines, b)
			break
		}
		lines = append(lines, b[:i+1])
		b = b[i+1:]
	}
	return lines
}

// Op is the kind of an Edit run.
type Op int8

const (
	OpEqual Op = iota
	OpDelete
	OpInsert
)

func (o Op) String() string {
	switch o {
	case OpEqual:
		return "equal"
	case OpDelete:
		return "delete"
	case OpInsert:
		return "insert"
	}
	return "unknown"
}

// Edit is one run of the normalized edit script. Equal uses A, B and Len;
// Delete uses A and Len; Insert uses B and Len. Indices are 0-based lines.
type Edit struct {
	Op  Op
	A   int
	B   int
	Len int
}

// Range is a half-open 0-based line range [Start, End).
type Range struct {
	Start, End int
}

// Len is the number of lines in r.
func (r Range) Len() int { return r.End - r.Start }

// DiffHunk is one changed run: lines Base of a were replaced by lines New of
// b. A pure insertion has an empty Base; a pure deletion an empty New.
type DiffHunk struct {
	Base Range
	New  Range
}

// MaxEditDistance bounds the Myers search. The algorithm keeps one snapshot
// of its frontier per round, so memory grows with the square of the edit
// distance (about 16 MB at the limit); past this many inserted plus deleted
// lines Myers gives up and Merge3 returns ErrTooLarge.
const MaxEditDistance = 2000

// MaxLines bounds the number of lines in any side of a line merge: splitting
// costs one slice header (24 bytes) per line, so a side of MaxTextBytes made
// only of '\n' would otherwise take about 200 MB per copy. Larger sides give
// ErrTooLarge (a whole-file conflict).
const MaxLines = 1 << 20

// rawOp is one step of the forward edit script: an Equal run of n lines
// starting at a in the old side and b in the new one, or a single Delete (of
// line a) or Insert (of line b), for which n is 1.
type rawOp struct {
	op   Op
	a, b int
	n    int
}

// myersOps returns the operations of line-diff3-v1 sections 2 and 3, in
// forward order, or ok=false when the edit distance exceeds MaxEditDistance.
// Unchanged lines come as runs, so memory follows the edit distance, not the
// file length.
func myersOps(a, b [][]byte) (ops []rawOp, ok bool) {
	n, m := len(a), len(b)
	maxD := n + m
	if maxD == 0 {
		return nil, true
	}
	// k stays within [-d, d+1] and d never passes min(maxD, MaxEditDistance).
	bound := min(maxD, MaxEditDistance)
	off := bound + 1
	v := make([]int, 2*bound+3)
	v[off+1] = 0
	// trace[d] holds V[-d..d] after round d.
	var trace [][]int32
	finalD := -1
	for d := 0; d <= maxD && finalD < 0; d++ {
		if d > MaxEditDistance {
			return nil, false
		}
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				x = v[off+k+1]
			} else {
				x = v[off+k-1] + 1
			}
			y := x - k
			for x < n && y < m && bytes.Equal(a[x], b[y]) {
				x++
				y++
			}
			v[off+k] = x
			if x >= n && y >= m {
				finalD = d
				break
			}
		}
		snap := make([]int32, 2*d+1)
		for i, x := range v[off-d : off+d+1] {
			snap[i] = int32(x)
		}
		trace = append(trace, snap)
	}

	get := func(d, k int) int {
		if d < 0 {
			return 0 // V_{-1} = {1: 0}; only k == 1 is ever read
		}
		return int(trace[d][k+d])
	}
	x, y := n, m
	for d := finalD; d >= 0; d-- {
		k := x - y
		var prevK int
		if k == -d || (k != d && get(d-1, k-1) < get(d-1, k+1)) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := get(d-1, prevK)
		prevY := prevX - prevK
		if run := min(x-prevX, y-prevY); run > 0 {
			ops = append(ops, rawOp{OpEqual, x - run, y - run, run})
			x -= run
			y -= run
		}
		if d > 0 {
			if x == prevX {
				ops = append(ops, rawOp{OpInsert, 0, prevY, 1})
			} else {
				ops = append(ops, rawOp{OpDelete, prevX, 0, 1})
			}
		}
		x, y = prevX, prevY
	}
	for i, j := 0, len(ops)-1; i < j; i, j = i+1, j-1 {
		ops[i], ops[j] = ops[j], ops[i]
	}
	return ops, true
}

// Myers returns the normalized edit script turning a into b
// (line-diff3-v1 section 4): every changed run is an optional Delete
// followed by an optional Insert, and changed runs are separated by Equal
// runs. ok=false means the edit distance exceeds MaxEditDistance.
func Myers(a, b [][]byte) (edits []Edit, ok bool) {
	ops, ok := myersOps(a, b)
	if !ok {
		return nil, false
	}
	for i := 0; i < len(ops); {
		if ops[i].op == OpEqual {
			start, l := ops[i], 0
			j := i
			for j < len(ops) && ops[j].op == OpEqual {
				l += ops[j].n
				j++
			}
			edits = append(edits, Edit{Op: OpEqual, A: start.a, B: start.b, Len: l})
			i = j
			continue
		}
		j := i
		var del, ins []rawOp
		for j < len(ops) && ops[j].op != OpEqual {
			if ops[j].op == OpDelete {
				del = append(del, ops[j])
			} else {
				ins = append(ins, ops[j])
			}
			j++
		}
		if len(del) > 0 {
			edits = append(edits, Edit{Op: OpDelete, A: del[0].a, Len: len(del)})
		}
		if len(ins) > 0 {
			edits = append(edits, Edit{Op: OpInsert, B: ins[0].b, Len: len(ins)})
		}
		i = j
	}
	return edits, true
}

// DiffLines returns one hunk per changed run of Myers(a, b), in ascending
// order (line-diff3-v1 section 5).
func DiffLines(a, b [][]byte) (hunks []DiffHunk, ok bool) {
	edits, ok := Myers(a, b)
	if !ok {
		return nil, false
	}
	return hunksOf(edits), true
}

func hunksOf(edits []Edit) []DiffHunk {
	var hunks []DiffHunk
	x, y := 0, 0
	for i := 0; i < len(edits); {
		e := edits[i]
		if e.Op == OpEqual {
			x += e.Len
			y += e.Len
			i++
			continue
		}
		h := DiffHunk{Base: Range{x, x}, New: Range{y, y}}
		if e.Op == OpDelete {
			x += e.Len
			h.Base.End = x
			i++
		}
		if i < len(edits) && edits[i].Op == OpInsert {
			y += edits[i].Len
			h.New.End = y
			i++
		}
		hunks = append(hunks, h)
	}
	return hunks
}
