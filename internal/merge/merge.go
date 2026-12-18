// Package merge is hum's per-file merge engine (7.4 step 4, 7.5): the pure,
// deterministic three-way merge behind core.FileMerger, and the compiler for
// the per-repo config file .hum/merge.yaml (merge rules and retention rules,
// core.HumConfigParser) with the glob matcher both sections share.
//
// # Sides
//
// The three inputs are named as everywhere in hum (D9): base is the common
// ancestor, target is the side being merged into (main, or a parent draft),
// draft is the draft itself. Never ours / theirs.
//
// # What Merge3 decides and what it leaves to the caller
//
// Merge3 sees only bytes. nil and empty content are the same thing to it, so
// a file that is absent on one side (add_add, modify_delete), mode bits,
// symlinks, case collisions and file/dir clashes are classified by core before
// or after calling it. ok=false with no hunks means "both sides changed and
// this strategy cannot combine them" (binary content, strategy none or
// regenerate); the caller reports it as binary / regenerate / both_modified.
//
// Rules shared by every strategy, checked first:
//
//   - target == draft: the result is target (both sides agree).
//   - target == base: the result is draft (only the draft changed).
//   - draft == base: the result is target (only the target changed).
//
// # Strategies
//
// text (default): diff3 over lines. Lines keep their "\n", so a last line with
// and without a newline are different lines, "\r\n" is plain content and CRLF
// files come back byte for byte. A chunk changed on one side takes that side,
// a chunk changed the same way on both sides is taken once, anything else is
// a conflict; changes on adjacent lines conflict. If any side is not text
// (IsText) the merge conflicts with no hunks.
//
// append: when both target and draft are base plus lines added at the end,
// the result is base, then the target's lines, then the draft's lines; a
// missing newline at the end of the target's part is added so the draft's
// first line starts on its own line. If the base has no final newline, each
// side's addition must start with the newline that ends the base's last line.
// Anything else falls back to text.
//
// none: both sides changed (and differently) is a conflict.
//
// regenerate (reserved in v0.1): like none; the caller adds the command.
//
// json, ast (later): merged as text until they exist; text never auto-merges
// overlapping edits, so this is safe, only less clever.
//
// # Hunks
//
// A conflict carries one hunk per conflicting chunk. Line ranges are 1-based
// and inclusive; an empty range (one side inserted, the other did not) is
// {From: n+1, To: n}, the gap after line n, so {1, 0} at the start of a file.
// Hunk text over HunkTextLimit bytes is left out with Truncated = true.
package merge

import (
	"bytes"
	"fmt"

	"github.com/airingursb/hum/internal/core"
)

// Merger implements core.FileMerger. The zero value is ready to use and safe
// for concurrent use.
type Merger struct{}

var _ core.FileMerger = Merger{}

// Merge3 merges base->target and base->draft with the given strategy. On
// conflict merged is nil, ok is false and hunks lists the conflicting regions
// (none for binary content or the none / regenerate strategies). err is only
// returned for a strategy value core does not define.
func (Merger) Merge3(strategy core.Strategy, base, target, draft []byte) (merged []byte, ok bool, hunks []core.Hunk, err error) {
	switch strategy {
	case core.StrategyText, core.StrategyAppend, core.StrategyNone,
		core.StrategyRegenerate, core.StrategyJSON, core.StrategyAST:
	default:
		return nil, false, nil, fmt.Errorf("merge: unknown strategy %d", strategy)
	}
	switch {
	case bytes.Equal(target, draft):
		return clone(target), true, nil, nil
	case bytes.Equal(target, base):
		return clone(draft), true, nil, nil
	case bytes.Equal(draft, base):
		return clone(target), true, nil, nil
	}
	// Both sides changed, and differently.
	switch strategy {
	case core.StrategyNone, core.StrategyRegenerate:
		return nil, false, nil, nil
	}
	if !IsText(base) || !IsText(target) || !IsText(draft) {
		return nil, false, nil, nil
	}
	if strategy == core.StrategyAppend {
		if out, appended := mergeAppend(base, target, draft); appended {
			return out, true, nil, nil
		}
	}
	r := merge3Lines(base, target, draft)
	if len(r.hunks) > 0 {
		return nil, false, r.hunks, nil
	}
	return r.merged, true, nil, nil
}

// clone returns a copy so callers never share memory with their inputs, and
// never returns nil for a successful merge.
func clone(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	return out
}
