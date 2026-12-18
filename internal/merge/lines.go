package merge

import (
	"bytes"
	"unicode/utf8"
)

// splitLines cuts content into lines that keep their "\n" terminator, so that
// concatenating the lines gives back the exact bytes. A last line without a
// terminator is its own line ("a" and "a\n" are different lines). "\r" is
// ordinary content, so CRLF files keep their line endings. Empty content has
// no lines.
func splitLines(b []byte) [][]byte {
	if len(b) == 0 {
		return nil
	}
	n := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		n++
	}
	out := make([][]byte, 0, n)
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			out = append(out, b)
			break
		}
		out = append(out, b[:i+1])
		b = b[i+1:]
	}
	return out
}

// interner maps distinct lines to small integers so the diff compares ints.
// One interner is shared by the three sides of a merge, so equal ids mean
// equal lines across files.
type interner struct {
	ids  map[string]int
	text [][]byte
}

func newInterner() *interner { return &interner{ids: make(map[string]int)} }

func (in *interner) intern(lines [][]byte) []int {
	out := make([]int, len(lines))
	for i, l := range lines {
		id, ok := in.ids[string(l)]
		if !ok {
			id = len(in.text)
			in.ids[string(l)] = id
			in.text = append(in.text, l)
		}
		out[i] = id
	}
	return out
}

// IsText reports whether content can be merged line by line: valid UTF-8 with
// no NUL byte. Empty content is text. Anything else is treated as binary: it
// is never merged, only taken whole when one side did not change it.
func IsText(b []byte) bool {
	return bytes.IndexByte(b, 0) < 0 && utf8.Valid(b)
}
