package merge

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"
)

// allocated returns the bytes f allocates.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A newline-only base with one line prepended on one side and one appended
// on the other used to allocate about 400 MB per MiB (one op per unchanged
// line, frontier sized by n+m): ~200 MB here. It must now cost a small multiple of the
// input: the split lines plus a bounded frontier.
func TestMerge3MemoryFollowsEditsNotLength(t *testing.T) {
	base := bytes.Repeat([]byte("\n"), MaxLines/2)
	ours := append([]byte("x\n"), base...)
	theirs := append(append([]byte{}, base...), "y\n"...)
	var res Result
	var err error
	n := allocated(func() { res, err = Merge3(base, ours, theirs) })
	if err != nil || !res.Clean {
		t.Fatalf("Merge3: clean=%v err=%v", res.Clean, err)
	}
	want := append(append([]byte("x\n"), base...), "y\n"...)
	if !bytes.Equal(res.Merged, want) {
		t.Fatal("merged content differs")
	}
	// 3 sides x 512Ki lines x 24 B of slice headers is 36 MiB; allow some slack.
	if n > 64<<20 {
		t.Fatalf("allocated %d MiB, want under 64", n>>20)
	}
}

func TestMerge3RejectsTooManyLines(t *testing.T) {
	base := bytes.Repeat([]byte("a\nb\n"), MaxLines/2) // exactly MaxLines lines
	ours := append([]byte("x\n"), base...)
	start := time.Now()
	n := allocated(func() {
		if _, err := Merge3(base, ours, base[2:]); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("err = %v, want ErrTooLarge", err)
		}
	})
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
	if n > 1<<20 {
		t.Fatalf("allocated %d KiB before refusing", n>>10)
	}
	if _, err := Merge3(base[2:], base[4:], base[6:]); err != nil {
		t.Fatalf("MaxLines-1 lines: %v", err)
	}
}

// A realistic large text file (MaxTextBytes, 16 MiB, ~230k lines) with scattered edits on
// both sides stays fast and small.
func TestMerge3LargeFileScatteredEdits(t *testing.T) {
	if testing.Short() {
		t.Skip("large")
	}
	var base bytes.Buffer
	for i := 0; base.Len() < MaxTextBytes-100; i++ {
		fmt.Fprintf(&base, "line %07d %s\n", i, bytes.Repeat([]byte("."), 60))
	}
	lines := SplitLines(base.Bytes())
	edit := func(step, off int, tag string) []byte {
		out := make([][]byte, len(lines))
		copy(out, lines)
		for i := off; i < len(out); i += step {
			out[i] = []byte(tag + string(out[i]))
		}
		return bytes.Join(out, nil)
	}
	ours, theirs := edit(len(lines)/900, 0, "O"), edit(len(lines)/900, 7, "T")
	start := time.Now()
	var res Result
	var err error
	n := allocated(func() { res, err = Merge3(base.Bytes(), ours, theirs) })
	if err != nil || !res.Clean {
		t.Fatalf("clean=%v err=%v", res.Clean, err)
	}
	t.Logf("%d lines, %v, %d MiB", len(lines), time.Since(start), n>>20)
	if n > 200<<20 {
		t.Fatalf("allocated %d MiB, want under 200", n>>20)
	}
}
