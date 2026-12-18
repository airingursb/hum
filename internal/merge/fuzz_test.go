package merge

import (
	"bytes"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// FuzzMerge3 feeds raw bytes to every strategy and checks the invariants that
// hold for any input. Seeds run in plain `go test`.
func FuzzMerge3(f *testing.F) {
	f.Add(uint8(1), []byte("a\nb\nc\n"), []byte("A\nb\nc\n"), []byte("a\nb\nC\n"))
	f.Add(uint8(1), []byte("a\nb"), []byte("a\nb\n"), []byte("a\nB"))
	f.Add(uint8(2), []byte("h\n"), []byte("h\nt"), []byte("h\nd\n"))
	f.Add(uint8(2), []byte("h"), []byte("h\nt"), []byte("hX"))
	f.Add(uint8(6), []byte("\x00"), []byte("\x01"), []byte("\x02"))
	f.Add(uint8(1), []byte("x\r\ny\r\n"), []byte("x\r\nY\r\n"), []byte("X\r\ny\r\n"))
	f.Add(uint8(1), []byte(""), []byte("a\n"), []byte("b\n"))
	f.Add(uint8(3), []byte("1"), []byte("2"), []byte("3"))
	f.Fuzz(func(t *testing.T, s uint8, base, target, draft []byte) {
		strategy := allStrategies[int(s)%len(allStrategies)]
		got, ok, hunks, err := Merger{}.Merge3(strategy, base, target, draft)
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if ok != (got != nil) {
			t.Fatalf("ok=%v but merged nil=%v", ok, got == nil)
		}
		if ok && len(hunks) > 0 {
			t.Fatal("hunks on a clean merge")
		}
		switch {
		case bytes.Equal(target, draft):
			if !ok || !bytes.Equal(got, target) {
				t.Fatal("target == draft did not give target")
			}
		case bytes.Equal(target, base):
			if !ok || !bytes.Equal(got, draft) {
				t.Fatal("target unchanged did not give draft")
			}
		case bytes.Equal(draft, base):
			if !ok || !bytes.Equal(got, target) {
				t.Fatal("draft unchanged did not give target")
			}
		}
		_, ok2, hunks2, _ := Merger{}.Merge3(strategy, base, draft, target)
		if ok != ok2 || len(hunks) != len(hunks2) {
			t.Fatalf("not symmetric: ok %v/%v hunks %d/%d", ok, ok2, len(hunks), len(hunks2))
		}
		if !ok && (!IsText(base) || !IsText(target) || !IsText(draft)) && len(hunks) > 0 {
			t.Fatal("hunks for binary content")
		}
		checkHunks(t, string(base), string(target), string(draft), hunks)
	})
}

// FuzzMerge3Lines drives the diff3 core directly with texts built from a small
// line alphabet, so the inputs are line-structured and share many lines.
func FuzzMerge3Lines(f *testing.F) {
	f.Add([]byte{1, 2, 3}, []byte{1, 9, 3}, []byte{1, 2, 8}, false)
	f.Add([]byte{1, 1, 1}, []byte{1, 1}, []byte{1, 1, 1, 1}, true)
	f.Add([]byte{}, []byte{4}, []byte{5}, false)
	f.Fuzz(func(t *testing.T, bb, tb, db []byte, noEOL bool) {
		base, target, draft := idsToText(bb, noEOL), idsToText(tb, noEOL), idsToText(db, false)
		if r := merge3Lines(base, target, base); len(r.hunks) != 0 || !bytes.Equal(r.merged, target) {
			t.Fatalf("merge(base, x, base) != x: %q", r.merged)
		}
		if r := merge3Lines(base, base, draft); len(r.hunks) != 0 || !bytes.Equal(r.merged, draft) {
			t.Fatalf("merge(base, base, x) != x: %q", r.merged)
		}
		if r := merge3Lines(base, target, target); len(r.hunks) != 0 || !bytes.Equal(r.merged, target) {
			t.Fatalf("merge(base, x, x) != x: %q", r.merged)
		}
		r1 := merge3Lines(base, target, draft)
		r2 := merge3Lines(base, draft, target)
		if (len(r1.hunks) == 0) != (len(r2.hunks) == 0) || len(r1.hunks) != len(r2.hunks) {
			t.Fatalf("conflict not symmetric: %d vs %d hunks", len(r1.hunks), len(r2.hunks))
		}
		if len(r1.hunks) == 0 && !bytes.Equal(r1.merged, r2.merged) {
			t.Fatalf("clean result depends on order: %q vs %q", r1.merged, r2.merged)
		}
		checkHunks(t, string(base), string(target), string(draft), r1.hunks)
	})
}

// FuzzAppend checks that two pure appends always merge and keep both parts.
func FuzzAppend(f *testing.F) {
	f.Add([]byte("log\n"), []byte("a\n"), []byte("b\n"))
	f.Add([]byte("log"), []byte("\na"), []byte("\nb"))
	f.Add([]byte(""), []byte("a"), []byte("b"))
	f.Fuzz(func(t *testing.T, base, x, y []byte) {
		if len(x) == 0 || len(y) == 0 || bytes.Equal(x, y) || !IsText(base) || !IsText(x) || !IsText(y) {
			return
		}
		if len(base) > 0 && base[len(base)-1] != '\n' && (x[0] != '\n' || y[0] != '\n') {
			return // not an append by definition
		}
		target := append(clone(base), x...)
		draft := append(clone(base), y...)
		got, ok, _, _ := Merger{}.Merge3(core.StrategyAppend, base, target, draft)
		if !ok {
			t.Fatal("two appends conflicted")
		}
		if !bytes.HasPrefix(got, target) && !bytes.HasPrefix(got, append(clone(target), '\n')) {
			t.Fatalf("result %q does not start with target %q", got, target)
		}
		tail := y
		if len(base) > 0 && base[len(base)-1] != '\n' {
			tail = y[1:]
		}
		if !bytes.HasSuffix(got, tail) {
			t.Fatalf("result %q does not end with the draft's addition %q", got, tail)
		}
	})
}

func idsToText(ids []byte, noEOL bool) []byte {
	var b bytes.Buffer
	for _, id := range ids {
		b.WriteString("line")
		b.WriteByte('a' + id%6)
		b.WriteByte('\n')
	}
	out := b.Bytes()
	if noEOL && len(out) > 0 {
		out = out[:len(out)-1]
	}
	return out
}
