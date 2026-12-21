package merge

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/airingursb/hum/internal/core"
)

const (
	// BinarySniffLen is how many leading bytes IsBinary looks at (git's
	// heuristic, as in scion).
	BinarySniffLen = 8000
	// MaxTextBytes is the largest side that is merged line by line or by
	// appending; larger files are treated like binary ones (whole-file
	// conflict). It equals pgcore.DefaultMergeMaxTextBytes, the deployment
	// default of HUM_MERGE_MAX_TEXT_BYTES, which core checks before reading
	// content (#85); MaxLines and MaxEditDistance keep the memory of a line
	// merge bounded at this size.
	MaxTextBytes = 16 << 20
	// HunkTextLimit caps the base + target + draft text inlined in one
	// conflict hunk; past it the text is dropped and Truncated is set, and
	// agents read the line ranges instead (design 7.5, 8.1).
	HunkTextLimit = 16 << 10
)

// IsBinary reports whether b has a NUL byte in its first BinarySniffLen
// bytes.
func IsBinary(b []byte) bool {
	if len(b) > BinarySniffLen {
		b = b[:BinarySniffLen]
	}
	return bytes.IndexByte(b, 0) >= 0
}

// Merger is the core.FileMerger used by the merge engine.
type Merger struct{}

var _ core.FileMerger = Merger{}

// Merge3 merges base->target and base->draft for one file.
//
// Trivial cases first, for every strategy: target == base gives draft,
// draft == base gives target, target == draft gives target. Otherwise:
//
//   - text (and the reserved ast): line-based diff3. Binary or oversized
//     content, or sides too far apart for a line diff, is a whole-file
//     conflict.
//   - json: three-way merge by object key (see json.go); one hunk per
//     conflicting key or element. Falls back to text when a side is not a
//     JSON object or array. The hunk says where the conflict is only by line
//     ranges: core.Hunk has no field for the JSON path ($.a.b), and adding
//     one is a change to the shared contract (core, api/openapi.yaml), so it
//     is left for that change; mergeJSON keeps the path internally.
//   - append: when both sides only appended to the base (target = base+X,
//     draft = base+Y) the result is base+X+Y, with a '\n' added after X if X
//     does not end in one; when the draft's addition already starts with the
//     target's whole lines (Y = X+Z, X ending in '\n'), the result is base+Y,
//     not X twice. The base must
//     be empty or end in '\n'; anything else falls back to text. Binary or
//     oversized content is a whole-file conflict, as for text.
//   - none and the reserved regenerate: a conflict.
//
// An unknown strategy is an error, even when the case is trivial.
//
// Core settles add_add, modify_delete and the mode before calling Merge3
// (design 7.5): base, target and draft all exist and are content.
//
// ok=false with no hunks is a whole-file conflict (report it as kind
// binary for binary content, otherwise as both_modified). Hunk line numbers
// are 1-based and inclusive; an empty range has To = From-1 and From is the
// line before which the change sits.
func (m Merger) Merge3(strategy core.Strategy, base, target, draft []byte) ([]byte, bool, []core.Hunk, error) {
	return m.Merge3With(strategy, MergeOptions{}, base, target, draft)
}

// Merge3With is Merge3 with the rule's options; Merge3 is Merge3With with
// none. Only json uses them (ArrayKeys); without them every JSON array is
// compared whole.
func (Merger) Merge3With(strategy core.Strategy, opts MergeOptions, base, target, draft []byte) ([]byte, bool, []core.Hunk, error) {
	switch strategy {
	case core.StrategyNone, core.StrategyRegenerate, core.StrategyAppend,
		core.StrategyText, core.StrategyJSON, core.StrategyAST:
	default:
		return nil, false, nil, fmt.Errorf("merge: unknown strategy %d", strategy)
	}
	switch {
	case bytes.Equal(target, base):
		return draft, true, nil, nil
	case bytes.Equal(draft, base), bytes.Equal(target, draft):
		return target, true, nil, nil
	}
	switch strategy {
	case core.StrategyNone, core.StrategyRegenerate:
		return nil, false, nil, nil
	case core.StrategyAppend:
		if !mergeable(base, target, draft) {
			return nil, false, nil, nil
		}
		if out, ok := appendBoth(base, target, draft); ok {
			return out, true, nil, nil
		}
	case core.StrategyJSON:
		if out, ok, hunks, _, done := mergeJSON(opts, base, target, draft); done {
			return out, ok, hunks, nil
		}
	}
	return mergeText(base, target, draft)
}

// mergeable reports whether every side is text of at most MaxTextBytes.
func mergeable(sides ...[]byte) bool {
	for _, s := range sides {
		if len(s) > MaxTextBytes || IsBinary(s) {
			return false
		}
	}
	return true
}

// Merge3ArrayKeys is Merge3With with the json array keys passed as a plain
// map, so the merge engine (internal/core/pgcore) can reach it through an
// optional interface without importing this package. It cannot be named
// Merge3With: that name is taken by the MergeOptions form.
func (m Merger) Merge3ArrayKeys(strategy core.Strategy, arrayKeys map[string]string, base, target, draft []byte) ([]byte, bool, []core.Hunk, error) {
	return m.Merge3With(strategy, MergeOptions{ArrayKeys: arrayKeys}, base, target, draft)
}

// appendBoth is the append-only fast path: base must be empty or end in
// '\n', and both sides must start with it.
func appendBoth(base, target, draft []byte) ([]byte, bool) {
	if len(base) > 0 && base[len(base)-1] != '\n' {
		return nil, false
	}
	if !bytes.HasPrefix(target, base) || !bytes.HasPrefix(draft, base) {
		return nil, false
	}
	x, y := target[len(base):], draft[len(base):]
	if x[len(x)-1] == '\n' && bytes.HasPrefix(y, x) {
		// the draft already carries the target's addition, whole lines (it
		// took them from main, then appended more): keep them once
		return append(append([]byte{}, base...), y...), true
	}
	out := make([]byte, 0, len(base)+len(x)+len(y)+1)
	out = append(out, base...)
	out = append(out, x...)
	if len(x) > 0 && x[len(x)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, y...)
	return out, true
}

func mergeText(base, target, draft []byte) ([]byte, bool, []core.Hunk, error) {
	if !mergeable(base, target, draft) {
		return nil, false, nil, nil
	}
	// ours = draft, theirs = target (HumLabels).
	res, err := Merge3(base, draft, target)
	if errors.Is(err, ErrTooLarge) {
		return nil, false, nil, nil
	}
	if err != nil {
		return nil, false, nil, err
	}
	if res.Clean {
		return res.Merged, true, nil, nil
	}
	b, d, t := SplitLines(base), SplitLines(draft), SplitLines(target)
	hunks := make([]core.Hunk, 0, len(res.Conflicts))
	for _, c := range res.Conflicts {
		h := core.Hunk{
			BaseLines:   lineRange(c.Base),
			TargetLines: lineRange(c.Theirs),
			DraftLines:  lineRange(c.Ours),
			Base:        string(bytes.Join(b[c.Base.Start:c.Base.End], nil)),
			Target:      string(bytes.Join(t[c.Theirs.Start:c.Theirs.End], nil)),
			Draft:       string(bytes.Join(d[c.Ours.Start:c.Ours.End], nil)),
		}
		if len(h.Base)+len(h.Target)+len(h.Draft) > HunkTextLimit {
			h.Base, h.Target, h.Draft, h.Truncated = "", "", "", true
		}
		hunks = append(hunks, h)
	}
	return nil, false, hunks, nil
}

func lineRange(r Range) core.LineRange {
	return core.LineRange{From: r.Start + 1, To: r.End}
}
