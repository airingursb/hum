package merge

// Line matching for the three-way merge: a longest common subsequence of two
// id sequences, found with Myers' O(ND) algorithm in its linear-space form
// (find a split point by running the search from both ends, then recurse on
// the two halves). Only the matching is needed, not an edit script.
//
// Any monotone matching of equal lines is a valid input to diff3; a shorter one
// only makes conflicts larger, never merges wrong. That is what makes the
// effort cap below safe: on very different large inputs the search stops early
// and splits at the furthest point it reached.

// diffBudget bounds the work of one split search to about this many steps.
const diffBudget = 1 << 27

// matchLines returns m with m[i] = index in b matched with a[i], or -1.
// The matched pairs are strictly increasing in both coordinates.
func matchLines(a, b []int) []int {
	m := make([]int, len(a))
	for i := range m {
		m[i] = -1
	}
	d := differ{a: a, b: b, match: m}
	d.compare(0, len(a), 0, len(b))
	return m
}

type differ struct {
	a, b  []int
	match []int
	vf    []int // scratch: forward furthest x per diagonal
	vb    []int // scratch: backward furthest x per diagonal
}

func (d *differ) compare(aLo, aHi, bLo, bHi int) {
	for aLo < aHi && bLo < bHi && d.a[aLo] == d.b[bLo] {
		d.match[aLo] = bLo
		aLo++
		bLo++
	}
	for aLo < aHi && bLo < bHi && d.a[aHi-1] == d.b[bHi-1] {
		aHi--
		bHi--
		d.match[aHi] = bHi
	}
	if aLo == aHi || bLo == bHi {
		return
	}
	x, y, ok := d.split(aLo, aHi, bLo, bHi)
	if !ok {
		return
	}
	d.compare(aLo, x, bLo, y)
	d.compare(x, aHi, y, bHi)
}

// split finds a point (x, y) on an optimal (or, past the effort cap, a good)
// edit path through a[aLo:aHi] x b[bLo:bHi]. Both ranges are non-empty and
// differ in their first and last element. ok=false means no useful split
// exists: the ranges share no line, or the search could not make progress.
func (d *differ) split(aLo, aHi, bLo, bHi int) (x, y int, ok bool) {
	a, b := d.a[aLo:aHi], d.b[bLo:bHi]
	n, m := len(a), len(b)
	maxD := (n + m + 1) / 2
	if lim := diffBudget / (n + m); lim < maxD {
		if lim < 64 {
			lim = 64
		}
		if lim < maxD {
			maxD = lim
		}
	}
	off := maxD
	size := 2*maxD + 2
	if cap(d.vf) < size {
		d.vf = make([]int, size)
		d.vb = make([]int, size)
	}
	vf, vb := d.vf[:size], d.vb[:size]
	for i := range vf {
		vf[i] = -1
		vb[i] = -1
	}
	vf[off+1] = 0
	vb[off+1] = 0
	delta := n - m
	odd := delta%2 != 0
	// Diagonals that have left the grid are skipped from these ends.
	fStart, fEnd, bStart, bEnd := 0, 0, 0, 0
	bestX, bestY := 0, 0

	for D := 0; D < maxD; D++ {
		for k := -D + fStart; k <= D-fEnd; k += 2 {
			i := off + k
			var x1 int
			if k == -D || (k != D && vf[i-1] < vf[i+1]) {
				x1 = vf[i+1]
			} else {
				x1 = vf[i-1] + 1
			}
			y1 := x1 - k
			for x1 < n && y1 < m && a[x1] == b[y1] {
				x1++
				y1++
			}
			vf[i] = x1
			switch {
			case x1 > n:
				fEnd += 2
			case y1 > m:
				fStart += 2
			default:
				if x1+y1 > bestX+bestY {
					bestX, bestY = x1, y1
				}
				if odd {
					j := off + delta - k
					if j >= 0 && j < size && vb[j] != -1 && x1 >= n-vb[j] {
						return d.splitAt(aLo, bLo, n, m, x1, y1)
					}
				}
			}
		}
		for k := -D + bStart; k <= D-bEnd; k += 2 {
			i := off + k
			var x2 int
			if k == -D || (k != D && vb[i-1] < vb[i+1]) {
				x2 = vb[i+1]
			} else {
				x2 = vb[i-1] + 1
			}
			y2 := x2 - k
			for x2 < n && y2 < m && a[n-x2-1] == b[m-y2-1] {
				x2++
				y2++
			}
			vb[i] = x2
			switch {
			case x2 > n:
				bEnd += 2
			case y2 > m:
				bStart += 2
			default:
				if !odd {
					j := off + delta - k
					if j >= 0 && j < size && vf[j] != -1 {
						x1 := vf[j]
						y1 := x1 - (j - off)
						if x1 >= n-x2 {
							return d.splitAt(aLo, bLo, n, m, x1, y1)
						}
					}
				}
			}
		}
	}
	if maxD < (n+m+1)/2 {
		// Effort cap reached: split at the furthest forward point.
		return d.splitAt(aLo, bLo, n, m, bestX, bestY)
	}
	return 0, 0, false
}

func (d *differ) splitAt(aLo, bLo, n, m, x, y int) (int, int, bool) {
	if (x == 0 && y == 0) || (x == n && y == m) || x < 0 || y < 0 || x > n || y > m {
		return 0, 0, false
	}
	return aLo + x, bLo + y, true
}
