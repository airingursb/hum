package e2e

import (
	"io"
	"testing"
)

func TestStrictSkips(t *testing.T) {
	rs := map[int]*result{
		1: {n: 1, status: "skip", reason: "no compose"},
		2: {n: 2, status: "pass"},
		3: {n: 3, status: "skip", reason: "partial: x"},
	}
	for _, c := range []struct {
		strict, allow string
		results       map[int]*result
		want          bool
	}{
		{"", "", rs, false},                 // not strict: skips are fine
		{"1", "", rs, true},                 // rows 1 and 3 skipped
		{"1", "1", rs, true},                // row 3 still skipped
		{"1", "1, 3", rs, false},            // both allowed
		{"1", "1", map[int]*result{}, true}, // nothing ran
		{"1", "", map[int]*result{2: {n: 2, status: "pass"}}, false},
	} {
		if got := strictSkips(c.results, c.strict, c.allow, io.Discard); got != c.want {
			t.Errorf("strict=%q allow=%q over %d rows: %v, want %v", c.strict, c.allow, len(c.results), got, c.want)
		}
	}
}
