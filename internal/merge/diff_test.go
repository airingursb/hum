package merge

import (
	"math/rand"
	"testing"
)

// lcsLen is the textbook O(nm) dynamic program, used as the reference for
// the length of an optimal matching.
func lcsLen(a, b []int) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			switch {
			case a[i-1] == b[j-1]:
				cur[j] = prev[j-1] + 1
			case prev[j] >= cur[j-1]:
				cur[j] = prev[j]
			default:
				cur[j] = cur[j-1]
			}
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// checkMatching verifies m is a valid monotone matching of equal elements
// and returns its size.
func checkMatching(t testing.TB, a, b, m []int) int {
	t.Helper()
	if len(m) != len(a) {
		t.Fatalf("match length %d, want %d", len(m), len(a))
	}
	last, n := -1, 0
	for i, j := range m {
		if j < 0 {
			continue
		}
		if j <= last || j >= len(b) {
			t.Fatalf("match not increasing or out of range at a[%d] -> b[%d] (last %d, len %d)", i, j, last, len(b))
		}
		if a[i] != b[j] {
			t.Fatalf("matched unequal elements a[%d]=%d b[%d]=%d", i, a[i], j, b[j])
		}
		last = j
		n++
	}
	return n
}

func TestMatchLinesSmall(t *testing.T) {
	cases := []struct{ a, b []int }{
		{nil, nil},
		{[]int{1}, nil},
		{nil, []int{1}},
		{[]int{1, 2, 3}, []int{1, 2, 3}},
		{[]int{1, 2, 3}, []int{3, 2, 1}},
		{[]int{1, 2, 3, 4, 5}, []int{1, 9, 3, 9, 5}},
		{[]int{1, 1, 1}, []int{1, 1}},
		{[]int{7, 8}, []int{9, 10, 11}},
		{[]int{1, 2, 1, 2, 1}, []int{2, 1, 2, 1, 2}},
	}
	for _, c := range cases {
		m := matchLines(c.a, c.b)
		if got, want := checkMatching(t, c.a, c.b, m), lcsLen(c.a, c.b); got != want {
			t.Errorf("matchLines(%v, %v) matched %d, want %d", c.a, c.b, got, want)
		}
	}
}

func TestMatchLinesRandomOptimal(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for iter := 0; iter < 3000; iter++ {
		alpha := 1 + r.Intn(6)
		a := randSeq(r, r.Intn(40), alpha)
		b := randSeq(r, r.Intn(40), alpha)
		m := matchLines(a, b)
		if got, want := checkMatching(t, a, b, m), lcsLen(a, b); got != want {
			t.Fatalf("iter %d: matched %d, want %d\na=%v\nb=%v", iter, got, want, a, b)
		}
	}
}

func TestMatchLinesEditedCopies(t *testing.T) {
	// Long sequences with few edits: the common case for real files.
	r := rand.New(rand.NewSource(2))
	for iter := 0; iter < 200; iter++ {
		a := randSeq(r, 200+r.Intn(300), 50)
		b := mutate(r, a, r.Intn(20), 50)
		m := matchLines(a, b)
		if got, want := checkMatching(t, a, b, m), lcsLen(a, b); got != want {
			t.Fatalf("iter %d: matched %d, want %d", iter, got, want)
		}
	}
}

func TestMatchLinesLargeDifferentStaysValid(t *testing.T) {
	// Big and unrelated inputs may hit the effort cap; the matching must
	// still be valid.
	r := rand.New(rand.NewSource(3))
	a := randSeq(r, 20000, 3)
	b := randSeq(r, 20000, 3)
	checkMatching(t, a, b, matchLines(a, b))
}

func randSeq(r *rand.Rand, n, alpha int) []int {
	s := make([]int, n)
	for i := range s {
		s[i] = r.Intn(alpha)
	}
	return s
}

// mutate applies k random insertions, deletions or replacements to a copy.
func mutate(r *rand.Rand, a []int, k, alpha int) []int {
	b := append([]int(nil), a...)
	for ; k > 0; k-- {
		p := 0
		if len(b) > 0 {
			p = r.Intn(len(b) + 1)
		}
		switch r.Intn(3) {
		case 0:
			b = append(b[:p], append([]int{alpha + r.Intn(alpha)}, b[p:]...)...)
		case 1:
			if p < len(b) {
				b = append(b[:p], b[p+1:]...)
			}
		default:
			if p < len(b) {
				b[p] = alpha + r.Intn(alpha)
			}
		}
	}
	return b
}

func FuzzMatchLines(f *testing.F) {
	f.Add([]byte("abcabba"), []byte("cbabac"))
	f.Add([]byte(""), []byte("x"))
	f.Add([]byte("aaaa"), []byte("aa"))
	f.Fuzz(func(t *testing.T, x, y []byte) {
		if len(x) > 200 || len(y) > 200 {
			return
		}
		a, b := bytesToIDs(x), bytesToIDs(y)
		m := matchLines(a, b)
		if got, want := checkMatching(t, a, b, m), lcsLen(a, b); got != want {
			t.Fatalf("matched %d, want %d", got, want)
		}
	})
}

func bytesToIDs(b []byte) []int {
	out := make([]int, len(b))
	for i, c := range b {
		out[i] = int(c % 8)
	}
	return out
}
