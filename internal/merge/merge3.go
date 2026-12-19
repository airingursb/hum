package merge

import (
	"bytes"
	"errors"
	"sort"
)

// ErrTooLarge means a side differs from the base by more than
// MaxEditDistance lines, or has MaxLines lines or more, so no line-level
// merge is attempted.
var ErrTooLarge = errors.New("merge: edit distance too large for a line merge")

// ConflictHunk is one conflicting region of a three-way merge, as half-open
// 0-based line ranges into base, ours and theirs.
type ConflictHunk struct {
	Base   Range
	Ours   Range
	Theirs Range
}

// Result is the outcome of Merge3: Clean with Merged, or the conflicting
// regions in order.
type Result struct {
	Clean     bool
	Merged    []byte
	Conflicts []ConflictHunk
}

// piece is one part of the assembled output: plain lines, or a conflict.
type piece struct {
	lines    [][]byte
	conflict *conflictPiece
}

type conflictPiece struct {
	hunk               ConflictHunk
	base, ours, theirs [][]byte
}

type sideHunk struct {
	DiffHunk
	theirs bool
}

// analyze runs line-diff3-v1 section 6 and returns the output pieces.
func analyze(base, ours, theirs []byte) ([]piece, error) {
	for _, s := range [][]byte{base, ours, theirs} {
		if bytes.Count(s, []byte{'\n'}) >= MaxLines {
			return nil, ErrTooLarge
		}
	}
	b, o, t := SplitLines(base), SplitLines(ours), SplitLines(theirs)
	ho, ok := DiffLines(b, o)
	if !ok {
		return nil, ErrTooLarge
	}
	ht, ok := DiffLines(b, t)
	if !ok {
		return nil, ErrTooLarge
	}
	all := make([]sideHunk, 0, len(ho)+len(ht))
	for _, h := range ho {
		all = append(all, sideHunk{h, false})
	}
	for _, h := range ht {
		all = append(all, sideHunk{h, true})
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Base.Start != all[j].Base.Start {
			return all[i].Base.Start < all[j].Base.Start
		}
		return all[i].Base.End < all[j].Base.End
	})

	var pieces []piece
	pos := 0 // next base line not yet emitted
	for i := 0; i < len(all); {
		rs, re := all[i].Base.Start, all[i].Base.End
		j := i + 1
		for j < len(all) && all[j].Base.Start <= re {
			if all[j].Base.End > re {
				re = all[j].Base.End
			}
			j++
		}
		region := all[i:j]
		i = j

		if pos < rs {
			pieces = append(pieces, piece{lines: b[pos:rs]})
		}
		pos = re

		var oh, th []DiffHunk
		for _, h := range region {
			if h.theirs {
				th = append(th, h.DiffHunk)
			} else {
				oh = append(oh, h.DiffHunk)
			}
		}
		switch {
		case len(th) == 0:
			text, _ := sideText(b, o, oh, rs, re)
			pieces = append(pieces, piece{lines: text})
		case len(oh) == 0:
			text, _ := sideText(b, t, th, rs, re)
			pieces = append(pieces, piece{lines: text})
		default:
			otext, orange := sideText(b, o, oh, rs, re)
			ttext, trange := sideText(b, t, th, rs, re)
			if linesEqual(otext, ttext) {
				pieces = append(pieces, piece{lines: otext})
				continue
			}
			pieces = append(pieces, piece{conflict: &conflictPiece{
				hunk: ConflictHunk{Base: Range{rs, re}, Ours: orange, Theirs: trange},
				base: b[rs:re], ours: otext, theirs: ttext,
			}})
		}
	}
	if pos < len(b) {
		pieces = append(pieces, piece{lines: b[pos:]})
	}
	return pieces, nil
}

// sideText builds one side's text of region [rs, re) from that side's hunks
// in it (ascending), and the range of that text within the side's lines.
func sideText(base, side [][]byte, hunks []DiffHunk, rs, re int) ([][]byte, Range) {
	var text [][]byte
	at := rs
	for _, h := range hunks {
		text = append(text, base[at:h.Base.Start]...)
		text = append(text, side[h.New.Start:h.New.End]...)
		at = h.Base.End
	}
	text = append(text, base[at:re]...)
	first, last := hunks[0], hunks[len(hunks)-1]
	r := Range{
		Start: first.New.Start - (first.Base.Start - rs),
		End:   last.New.End + (re - last.Base.End),
	}
	return text, r
}

func linesEqual(x, y [][]byte) bool {
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if !bytes.Equal(x[i], y[i]) {
			return false
		}
	}
	return true
}

// Merge3 merges base->ours and base->theirs line by line (line-diff3-v1
// section 6). Output is byte-exact: terminators, '\r' and an unterminated
// last line are kept as the side that supplied them had them. The result
// does not depend on which side is called ours, apart from the order of
// the ranges in conflict hunks. err is ErrTooLarge when a side is too far
// from the base for a line merge.
func Merge3(base, ours, theirs []byte) (Result, error) {
	pieces, err := analyze(base, ours, theirs)
	if err != nil {
		return Result{}, err
	}
	var conflicts []ConflictHunk
	for _, p := range pieces {
		if p.conflict != nil {
			conflicts = append(conflicts, p.conflict.hunk)
		}
	}
	if len(conflicts) > 0 {
		return Result{Conflicts: conflicts}, nil
	}
	var out bytes.Buffer
	for _, p := range pieces {
		for _, l := range p.lines {
			out.Write(l)
		}
	}
	return Result{Clean: true, Merged: out.Bytes()}, nil
}

// Labels are the names written after the conflict markers.
type Labels struct {
	Ours, Base, Theirs string
}

// ScionLabels are the labels of the golden vectors.
var ScionLabels = Labels{Ours: "ours", Base: "base", Theirs: "theirs"}

// HumLabels name the sides the way hum's API does (design 7.5, D9): the
// draft's own side first, then the base, then the side merged into.
var HumLabels = Labels{Ours: "draft", Base: "base", Theirs: "target"}

// RenderMarkers renders a working-copy file with conflict markers for the
// client (never stored server-side). Resolved regions are written as Merge3
// would; each conflict becomes "<<<<<<< ours", ours text, "||||||| base",
// base text, "=======", theirs text, ">>>>>>> theirs" with the given labels.
// A '\n' is added before a marker only when the output so far is non-empty
// and does not end in '\n'. Without conflicts the result equals the merge.
func RenderMarkers(base, ours, theirs []byte, l Labels) ([]byte, error) {
	pieces, err := analyze(base, ours, theirs)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	marker := func(m string) {
		if out.Len() > 0 && out.Bytes()[out.Len()-1] != '\n' {
			out.WriteByte('\n')
		}
		out.WriteString(m)
		out.WriteByte('\n')
	}
	write := func(lines [][]byte) {
		for _, x := range lines {
			out.Write(x)
		}
	}
	for _, p := range pieces {
		if p.conflict == nil {
			write(p.lines)
			continue
		}
		marker("<<<<<<< " + l.Ours)
		write(p.conflict.ours)
		marker("||||||| " + l.Base)
		write(p.conflict.base)
		marker("=======")
		write(p.conflict.theirs)
		marker(">>>>>>> " + l.Theirs)
	}
	return out.Bytes(), nil
}
