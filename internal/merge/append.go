package merge

import "bytes"

// mergeAppend handles the append strategy (7.5, acceptance 11 and 20). It
// reports appended=false when either side did more than add lines at the end
// of base; the caller then falls back to the text merge.
//
// Both sides are known to differ from base and from each other.
func mergeAppend(base, target, draft []byte) (out []byte, appended bool) {
	x, okT := addedLines(base, target)
	y, okD := addedLines(base, draft)
	if !okT || !okD {
		return nil, false
	}
	head := base
	if len(base) > 0 && base[len(base)-1] != '\n' {
		// Each addition starts with the "\n" ending base's last line; write
		// it once and keep the rest of each addition.
		head = append(clone(base), '\n')
		x, y = x[1:], y[1:]
	}
	out = make([]byte, 0, len(head)+len(x)+len(y)+1)
	out = append(out, head...)
	out = append(out, x...)
	if len(x) > 0 && len(y) > 0 && x[len(x)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, y...)
	return out, true
}

// addedLines returns what side added after base, if side is base followed by
// whole new lines. When base is non-empty and has no final newline, the
// addition must begin with "\n": extending base's last line is an edit, not
// an append.
func addedLines(base, side []byte) ([]byte, bool) {
	if len(side) < len(base) || !bytes.Equal(side[:len(base)], base) {
		return nil, false
	}
	add := side[len(base):]
	if len(base) > 0 && base[len(base)-1] != '\n' && len(add) > 0 && add[0] != '\n' {
		return nil, false
	}
	return add, true
}
