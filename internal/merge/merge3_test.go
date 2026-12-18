package merge

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// m3 is one hand-written three-way case. All cases in this file were written
// for hum; none is taken from another project.
type m3 struct {
	name                 string
	strategy             core.Strategy // zero means text
	base, target, draft  string
	want                 string // merged content when the merge is clean
	conflict             bool
	hunks                []core.Hunk // checked exactly when non-nil
	nHunks               int         // checked when > 0 (and hunks is nil)
	skipSymmetricContent bool        // clean result depends on side order (append)
}

// ls joins lines with "\n" and ends with "\n".
func ls(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

func lr(from, to int) core.LineRange { return core.LineRange{From: from, To: to} }

var text = core.StrategyText

var merge3Cases = []m3{
	// --- shortcuts: unchanged sides and identical edits -------------------
	{name: "all equal", base: ls("a", "b"), target: ls("a", "b"), draft: ls("a", "b"), want: ls("a", "b")},
	{name: "all empty", want: ""},
	{name: "only target changed", base: ls("a", "b"), target: ls("a", "B"), draft: ls("a", "b"), want: ls("a", "B")},
	{name: "only draft changed", base: ls("a", "b"), target: ls("a", "b"), draft: ls("A", "b"), want: ls("A", "b")},
	{name: "same edit both sides", base: ls("a", "b", "c"), target: ls("a", "X", "c"), draft: ls("a", "X", "c"), want: ls("a", "X", "c")},
	{name: "both rewrote file identically", base: ls("old"), target: ls("new", "lines"), draft: ls("new", "lines"), want: ls("new", "lines")},
	{name: "both emptied file", base: ls("a", "b"), target: "", draft: "", want: ""},
	{name: "draft emptied, target unchanged", base: ls("a"), target: ls("a"), draft: "", want: ""},
	{name: "target emptied, draft unchanged", base: ls("a"), target: "", draft: ls("a"), want: ""},
	{name: "identical add on empty base", base: "", target: ls("x"), draft: ls("x"), want: ls("x")},
	{name: "only draft added to empty base", base: "", target: "", draft: ls("x", "y"), want: ls("x", "y")},

	// --- clean merges of separate edits ----------------------------------
	{name: "edit first and last line", base: ls("a", "b", "c"), target: ls("A", "b", "c"), draft: ls("a", "b", "C"), want: ls("A", "b", "C")},
	{name: "edit separated by two lines", base: ls("1", "2", "3", "4", "5"), target: ls("1x", "2", "3", "4", "5"), draft: ls("1", "2", "3", "4x", "5"), want: ls("1x", "2", "3", "4x", "5")},
	{name: "insert at top and at bottom", base: ls("m"), target: ls("top", "m"), draft: ls("m", "bottom"), want: ls("top", "m", "bottom")},
	{name: "insert at bottom and at top", base: ls("m"), target: ls("m", "bottom"), draft: ls("top", "m"), want: ls("top", "m", "bottom")},
	{name: "insert in two different gaps", base: ls("a", "b", "c"), target: ls("a", "t", "b", "c"), draft: ls("a", "b", "d", "c"), want: ls("a", "t", "b", "d", "c")},
	{name: "delete one line, edit another", base: ls("a", "b", "c", "d"), target: ls("a", "c", "d"), draft: ls("a", "b", "c", "D"), want: ls("a", "c", "D")},
	{name: "delete first, delete last", base: ls("a", "b", "c"), target: ls("b", "c"), draft: ls("a", "b"), want: ls("b")},
	{name: "target deletes block, draft inserts after it", base: ls("h", "x1", "x2", "k", "tail"), target: ls("h", "k", "tail"), draft: ls("h", "x1", "x2", "k", "new", "tail"), want: ls("h", "k", "new", "tail")},
	{name: "many interleaved edits", base: ls("1", "2", "3", "4", "5", "6", "7", "8", "9"), target: ls("1t", "2", "3", "4", "5t", "6", "7", "8", "9t"), draft: ls("1", "2", "3d", "4", "5", "6", "7d", "8", "9"), want: ls("1t", "2", "3d", "4", "5t", "6", "7d", "8", "9t")},
	{name: "interleaved edits on adjacent lines conflict", base: ls("1", "2", "3", "4", "5", "6", "7", "8", "9"), target: ls("1t", "2", "3", "4t", "5", "6", "7t", "8", "9"), draft: ls("1", "2", "3d", "4", "5", "6d", "7", "8", "9d"), conflict: true, nHunks: 2},
	{name: "target adds function, draft edits other function", base: ls("func a() {", "\treturn 1", "}", "", "func b() {", "\treturn 2", "}"), target: ls("func a() {", "\treturn 1", "}", "", "func c() {", "\treturn 3", "}", "", "func b() {", "\treturn 2", "}"), draft: ls("func a() {", "\treturn 1", "}", "", "func b() {", "\treturn 22", "}"), want: ls("func a() {", "\treturn 1", "}", "", "func c() {", "\treturn 3", "}", "", "func b() {", "\treturn 22", "}")},
	{name: "one side identical edit plus extra edit", base: ls("a", "b", "c", "d", "e"), target: ls("A", "b", "c", "d", "e"), draft: ls("A", "b", "c", "d", "E"), want: ls("A", "b", "c", "d", "E")},
	{name: "both delete the same line, one edits elsewhere", base: ls("a", "b", "c", "d"), target: ls("a", "c", "d"), draft: ls("a", "c", "D"), want: ls("a", "c", "D")},
	{name: "duplicate lines keep alignment", base: ls("x", "x", "x", "y"), target: ls("x", "x", "x", "Y"), draft: ls("z", "x", "x", "x", "y"), want: ls("z", "x", "x", "x", "Y")},
	{name: "blank lines between paragraphs", base: ls("p1", "", "p2", "", "p3"), target: ls("P1", "", "p2", "", "p3"), draft: ls("p1", "", "p2", "", "P3"), want: ls("P1", "", "p2", "", "P3")},
	{name: "target deletes everything but one stable line", base: ls("a", "keep", "b"), target: ls("keep"), draft: ls("a", "keep", "b"), want: ls("keep")},
	{name: "deleted line next to an insertion conflicts", base: ls("a", "keep", "b"), target: ls("keep"), draft: ls("a", "keep", "b", "c"), conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(3, 3), TargetLines: lr(2, 1), DraftLines: lr(3, 4), Base: "b\n", Target: "", Draft: "b\nc\n"}}},
	{name: "draft grows file, target shrinks elsewhere", base: ls("1", "2", "3", "4", "5", "6"), target: ls("1", "2", "3", "4"), draft: ls("0", "1", "2", "3", "4", "5", "6"), want: ls("0", "1", "2", "3", "4")},
	{name: "insert before and after a shared stable line", base: ls("s"), target: ls("before", "s"), draft: ls("s", "after"), want: ls("before", "s", "after")},
	{name: "same insertion plus separate edit", base: ls("a", "b", "c"), target: ls("a", "new", "b", "c"), draft: ls("a", "new", "b", "C"), want: ls("a", "new", "b", "C")},
	{name: "whitespace-only change is a change", base: ls("a", "b", "c"), target: ls("a ", "b", "c"), draft: ls("a", "b", "c\t"), want: ls("a ", "b", "c\t")},
	{name: "indentation change and edit far away", base: ls("if x {", "y()", "}", "z", "w"), target: ls("if x {", "\ty()", "}", "z", "w"), draft: ls("if x {", "y()", "}", "z", "W"), want: ls("if x {", "\ty()", "}", "z", "W")},

	// --- conflicts ---------------------------------------------------------
	{name: "same line edited differently", base: ls("a", "b", "c"), target: ls("a", "T", "c"), draft: ls("a", "D", "c"), conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(2, 2), TargetLines: lr(2, 2), DraftLines: lr(2, 2), Base: "b\n", Target: "T\n", Draft: "D\n"}}},
	{name: "adjacent lines edited", base: ls("a", "b", "c"), target: ls("A", "b", "c"), draft: ls("a", "B", "c"), conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(1, 2), TargetLines: lr(1, 2), DraftLines: lr(1, 2), Base: "a\nb\n", Target: "A\nb\n", Draft: "a\nB\n"}}},
	{name: "different insertions at same gap", base: ls("a", "b"), target: ls("a", "t", "b"), draft: ls("a", "d", "b"), conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(2, 1), TargetLines: lr(2, 2), DraftLines: lr(2, 2), Base: "", Target: "t\n", Draft: "d\n"}}},
	{name: "different insertions at file start", base: ls("a"), target: ls("t", "a"), draft: ls("d", "a"), conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(1, 0), TargetLines: lr(1, 1), DraftLines: lr(1, 1), Base: "", Target: "t\n", Draft: "d\n"}}},
	{name: "different insertions at file end", base: ls("a"), target: ls("a", "t"), draft: ls("a", "d"), conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(2, 1), TargetLines: lr(2, 2), DraftLines: lr(2, 2), Base: "", Target: "t\n", Draft: "d\n"}}},
	{name: "delete versus modify same line", base: ls("a", "b", "c"), target: ls("a", "c"), draft: ls("a", "B", "c"), conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(2, 2), TargetLines: lr(2, 1), DraftLines: lr(2, 2), Base: "b\n", Target: "", Draft: "B\n"}}},
	{name: "modify versus delete same line", base: ls("a", "b", "c"), target: ls("a", "B", "c"), draft: ls("a", "c"), conflict: true, nHunks: 1},
	{name: "overlapping deletions of different size", base: ls("a", "b", "c", "d"), target: ls("a", "d"), draft: ls("a", "c", "d"), conflict: true, nHunks: 1},
	{name: "edit next to insertion", base: ls("x", "y", "z"), target: ls("x", "Y", "z"), draft: ls("x", "y", "ins", "z"), conflict: true, nHunks: 1},
	{name: "both rewrote whole file", base: ls("1", "2"), target: ls("a", "b"), draft: ls("c", "d"), conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(1, 2), TargetLines: lr(1, 2), DraftLines: lr(1, 2), Base: "1\n2\n", Target: "a\nb\n", Draft: "c\nd\n"}}},
	{name: "two separate conflicts", base: ls("a", "s", "b"), target: ls("A1", "s", "B1"), draft: ls("A2", "s", "B2"), conflict: true,
		hunks: []core.Hunk{
			{BaseLines: lr(1, 1), TargetLines: lr(1, 1), DraftLines: lr(1, 1), Base: "a\n", Target: "A1\n", Draft: "A2\n"},
			{BaseLines: lr(3, 3), TargetLines: lr(3, 3), DraftLines: lr(3, 3), Base: "b\n", Target: "B1\n", Draft: "B2\n"},
		}},
	{name: "one conflict among clean edits", base: ls("1", "2", "3", "4", "5"), target: ls("1t", "2", "3T", "4", "5"), draft: ls("1", "2", "3D", "4", "5d"), conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(3, 3), TargetLines: lr(3, 3), DraftLines: lr(3, 3), Base: "3\n", Target: "3T\n", Draft: "3D\n"}}},
	{name: "conflict after target insertion shifts lines", base: ls("a", "b", "c"), target: ls("new1", "new2", "a", "b", "C1"), draft: ls("a", "b", "C2"), conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(3, 3), TargetLines: lr(5, 5), DraftLines: lr(3, 3), Base: "c\n", Target: "C1\n", Draft: "C2\n"}}},
	{name: "both appended different lines (text)", base: ls("log1"), target: ls("log1", "log2"), draft: ls("log1", "log3"), conflict: true, nHunks: 1},
	{name: "target edits, draft deletes whole file", base: ls("a", "b"), target: ls("a", "B"), draft: "", conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(1, 2), TargetLines: lr(1, 2), DraftLines: lr(1, 0), Base: "a\nb\n", Target: "a\nB\n", Draft: ""}}},
	{name: "both added different content to empty base", base: "", target: ls("x"), draft: ls("y"), conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(1, 0), TargetLines: lr(1, 1), DraftLines: lr(1, 1), Base: "", Target: "x\n", Draft: "y\n"}}},
	{name: "add/add sharing a first line", base: "", target: ls("x", "y"), draft: ls("x", "z"), conflict: true, nHunks: 1},
	{name: "swap versus edit", base: ls("a", "b"), target: ls("b", "a"), draft: ls("a", "B"), conflict: true, nHunks: 1},
	{name: "three conflicts", base: ls("a", "1", "b", "2", "c"), target: ls("at", "1", "bt", "2", "ct"), draft: ls("ad", "1", "bd", "2", "cd"), conflict: true, nHunks: 3},
	{name: "conflict on a duplicated line", base: ls("x", "x"), target: ls("x", "y"), draft: ls("x", "z"), conflict: true, nHunks: 1},

	// --- final newline -----------------------------------------------------
	{name: "no final newline: edits far apart", base: "a\nb\nc", target: "A\nb\nc", draft: "a\nb\nC", want: "A\nb\nC"},
	{name: "target adds final newline, draft edits first line", base: "a\nb\nc", target: "a\nb\nc\n", draft: "A\nb\nc", want: "A\nb\nc\n"},
	{name: "target removes final newline, draft edits first line", base: "a\nb\nc\n", target: "a\nb\nc", draft: "A\nb\nc\n", want: "A\nb\nc"},
	{name: "both add final newline", base: "a\nb", target: "a\nb\n", draft: "a\nb\n", want: "a\nb\n"},
	{name: "add final newline versus edit last line", base: "a\nb", target: "a\nb\n", draft: "a\nB", conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(2, 2), TargetLines: lr(2, 2), DraftLines: lr(2, 2), Base: "b", Target: "b\n", Draft: "B"}}},
	{name: "remove final newline versus append", base: "a\nb\n", target: "a\nb", draft: "a\nb\nc\n", conflict: true, nHunks: 1},
	{name: "append after missing newline versus first-line edit", base: "a\nm\nb", target: "a\nm\nb\nc", draft: "A\nm\nb", want: "A\nm\nb\nc"},
	{name: "append after missing newline next to an edit conflicts", base: "a\nb", target: "a\nb\nc", draft: "A\nb", conflict: true, nHunks: 1},
	{name: "both append after missing newline", base: "a\nb", target: "a\nb\nc", draft: "a\nb\nd", conflict: true, nHunks: 1},
	{name: "single line without newline edited on both sides", base: "x", target: "y", draft: "z", conflict: true,
		hunks: []core.Hunk{{BaseLines: lr(1, 1), TargetLines: lr(1, 1), DraftLines: lr(1, 1), Base: "x", Target: "y", Draft: "z"}}},
	{name: "file of blank lines, edits at both ends", base: "\n\n\n\n", target: "t\n\n\n\n", draft: "\n\n\n\nd\n", want: "t\n\n\n\nd\n"},
	{name: "missing newline survives when last line untouched", base: "a\nb\nlast", target: "A\nb\nlast", draft: "a\nB\nlast", conflict: true, nHunks: 1},
	{name: "missing newline survives clean merge", base: "a\nb\nc\nlast", target: "A\nb\nc\nlast", draft: "a\nb\nC\nlast", want: "A\nb\nC\nlast"},

	// --- CRLF and other bytes kept as content -------------------------------
	{name: "crlf edits far apart", base: "a\r\nb\r\nc\r\n", target: "A\r\nb\r\nc\r\n", draft: "a\r\nb\r\nC\r\n", want: "A\r\nb\r\nC\r\n"},
	{name: "crlf insert keeps both endings", base: "a\r\nb\r\n", target: "a\r\nb\r\nc\r\n", draft: "z\r\na\r\nb\r\n", want: "z\r\na\r\nb\r\nc\r\n"},
	{name: "mixed endings preserved", base: "a\r\nb\nc\r\n", target: "A\r\nb\nc\r\n", draft: "a\r\nb\nC\r\n", want: "A\r\nb\nC\r\n"},
	{name: "converting to crlf versus edit conflicts", base: ls("a", "b"), target: "a\r\nb\r\n", draft: ls("a", "B"), conflict: true, nHunks: 1},
	{name: "lone carriage returns are not line breaks", base: "a\rb\nc\n", target: "a\rB\nc\n", draft: "a\rb\nC\n", conflict: true, nHunks: 1},
	{name: "crlf without final newline", base: "a\r\nb", target: "A\r\nb", draft: "a\r\nB", conflict: true, nHunks: 1},
	{name: "crlf without final newline, edits apart", base: "a\r\nm\r\nb", target: "A\r\nm\r\nb", draft: "a\r\nm\r\nB", want: "A\r\nm\r\nB"},

	// --- unicode -------------------------------------------------------------
	{name: "cjk lines", base: ls("第一行", "第二行", "第三行"), target: ls("第一行（改）", "第二行", "第三行"), draft: ls("第一行", "第二行", "第三行（改）"), want: ls("第一行（改）", "第二行", "第三行（改）")},
	{name: "emoji conflict", base: ls("ok"), target: ls("👍"), draft: ls("👎"), conflict: true, nHunks: 1},
	{name: "combining characters differ", base: ls("cafe", "-", "x"), target: ls("cafe\u0301", "-", "x"), draft: ls("cafe", "-", "y"), want: ls("cafe\u0301", "-", "y")},

	// --- append strategy --------------------------------------------------
	{name: "append: one line each", strategy: core.StrategyAppend, base: ls("# log", "a"), target: ls("# log", "a", "t"), draft: ls("# log", "a", "d"), want: ls("# log", "a", "t", "d"), skipSymmetricContent: true},
	{name: "append: several lines each", strategy: core.StrategyAppend, base: ls("h"), target: ls("h", "t1", "t2"), draft: ls("h", "d1", "d2", "d3"), want: ls("h", "t1", "t2", "d1", "d2", "d3"), skipSymmetricContent: true},
	{name: "append: empty base", strategy: core.StrategyAppend, base: "", target: ls("t"), draft: ls("d"), want: ls("t", "d"), skipSymmetricContent: true},
	{name: "append: target part without final newline", strategy: core.StrategyAppend, base: ls("h"), target: "h\nt", draft: ls("h", "d"), want: ls("h", "t", "d"), skipSymmetricContent: true},
	{name: "append: draft part without final newline", strategy: core.StrategyAppend, base: ls("h"), target: ls("h", "t"), draft: "h\nd", want: "h\nt\nd", skipSymmetricContent: true},
	{name: "append: neither part ends in newline", strategy: core.StrategyAppend, base: ls("h"), target: "h\nt", draft: "h\nd", want: "h\nt\nd", skipSymmetricContent: true},
	{name: "append: base without final newline", strategy: core.StrategyAppend, base: "h", target: "h\nt\n", draft: "h\nd", want: "h\nt\nd", skipSymmetricContent: true},
	{name: "append: base without final newline, parts without either", strategy: core.StrategyAppend, base: "h", target: "h\nt", draft: "h\nd", want: "h\nt\nd", skipSymmetricContent: true},
	{name: "append: target only terminated base's last line", strategy: core.StrategyAppend, base: "h", target: "h\n", draft: "h\nd\n", want: "h\nd\n"},
	{name: "append: draft adds blank line then text", strategy: core.StrategyAppend, base: ls("h"), target: "h\nt", draft: "h\n\nd\n", want: "h\nt\n\nd\n", skipSymmetricContent: true},
	{name: "append: crlf lines", strategy: core.StrategyAppend, base: "h\r\n", target: "h\r\nt\r\n", draft: "h\r\nd\r\n", want: "h\r\nt\r\nd\r\n", skipSymmetricContent: true},
	{name: "append: identical additions are kept once", strategy: core.StrategyAppend, base: ls("h"), target: ls("h", "same"), draft: ls("h", "same"), want: ls("h", "same")},
	{name: "append: one side edited the top, falls back to text", strategy: core.StrategyAppend, base: ls("title", "a"), target: ls("TITLE", "a"), draft: ls("title", "a", "d"), want: ls("TITLE", "a", "d")},
	{name: "append: one side edited the last line, falls back and conflicts", strategy: core.StrategyAppend, base: ls("a", "b"), target: ls("a", "b", "c"), draft: ls("a", "B"), conflict: true, nHunks: 1},
	{name: "append: extending the unterminated last line is an edit", strategy: core.StrategyAppend, base: "a\nb", target: "a\nbX", draft: "a\nb\nd", conflict: true, nHunks: 1},
	{name: "append: one side only appended, other unchanged", strategy: core.StrategyAppend, base: ls("h"), target: ls("h"), draft: ls("h", "d"), want: ls("h", "d")},
	{name: "append: deletion on one side falls back and conflicts", strategy: core.StrategyAppend, base: ls("a", "b"), target: ls("a"), draft: ls("a", "b", "d"), conflict: true, nHunks: 1},
	{name: "append: binary additions conflict", strategy: core.StrategyAppend, base: ls("h"), target: "h\n\x00t", draft: "h\nd\n", conflict: true},
	{name: "append: cjk lines", strategy: core.StrategyAppend, base: ls("时间线"), target: ls("时间线", "甲：完成"), draft: ls("时间线", "乙：开始"), want: ls("时间线", "甲：完成", "乙：开始"), skipSymmetricContent: true},

	// --- none, regenerate, reserved strategies -------------------------------
	{name: "none: both changed conflicts without hunks", strategy: core.StrategyNone, base: ls("a", "b"), target: ls("A", "b"), draft: ls("a", "B"), conflict: true, hunks: []core.Hunk{}},
	{name: "none: only target changed", strategy: core.StrategyNone, base: "v1", target: "v2", draft: "v1", want: "v2"},
	{name: "none: only draft changed", strategy: core.StrategyNone, base: "v1", target: "v1", draft: "v3", want: "v3"},
	{name: "none: same change", strategy: core.StrategyNone, base: "v1", target: "v2", draft: "v2", want: "v2"},
	{name: "regenerate: both changed conflicts", strategy: core.StrategyRegenerate, base: ls("h1"), target: ls("h2"), draft: ls("h3"), conflict: true, hunks: []core.Hunk{}},
	{name: "regenerate: one side changed", strategy: core.StrategyRegenerate, base: ls("h1"), target: ls("h1"), draft: ls("h3"), want: ls("h3")},
	{name: "json: merged as text until it exists", strategy: core.StrategyJSON, base: ls("{", `  "a": 1,`, `  "b": 2`, "}"), target: ls("{", `  "a": 10,`, `  "b": 2`, "}"), draft: ls("{", `  "a": 1,`, `  "b": 2`, `}`, ""), want: ls("{", `  "a": 10,`, `  "b": 2`, "}", "")},
	{name: "ast: merged as text until it exists", strategy: core.StrategyAST, base: ls("a", "b", "c"), target: ls("A", "b", "c"), draft: ls("a", "b", "C"), want: ls("A", "b", "C")},

	// --- binary and non-UTF-8 content ----------------------------------------
	{name: "binary: only target changed", base: "\x00\x01", target: "\x00\x02", draft: "\x00\x01", want: "\x00\x02"},
	{name: "binary: only draft changed", base: "\x00\x01", target: "\x00\x01", draft: "\x00\x03", want: "\x00\x03"},
	{name: "binary: both changed", base: "\x00\x01", target: "\x00\x02", draft: "\x00\x03", conflict: true, hunks: []core.Hunk{}},
	{name: "binary: same change", base: "\x00\x01", target: "\x00\x09", draft: "\x00\x09", want: "\x00\x09"},
	{name: "binary: invalid utf-8 on one changed side", base: ls("a", "b"), target: "a\n\xff\n", draft: ls("A", "b"), conflict: true, hunks: []core.Hunk{}},
	{name: "binary: text base, binary target, text draft", base: ls("a"), target: "\x00", draft: ls("b"), conflict: true, hunks: []core.Hunk{}},
	{name: "binary: base binary, both sides became text", base: "\x00", target: ls("t"), draft: ls("d"), conflict: true, hunks: []core.Hunk{}},
	{name: "binary: nul in the middle of a text file", base: ls("a", "b", "c"), target: "A\nb\nc\n", draft: "a\nb\x00\nc\n", conflict: true, hunks: []core.Hunk{}},
	{name: "binary: none strategy with one side changed", strategy: core.StrategyNone, base: "\x89PNG\x00a", target: "\x89PNG\x00a", draft: "\x89PNG\x00b", want: "\x89PNG\x00b"},
}

func TestMerge3Cases(t *testing.T) {
	if n := len(merge3Cases); n < 90 {
		t.Fatalf("only %d cases; keep at least 90", n)
	}
	seen := map[string]bool{}
	for _, c := range merge3Cases {
		if seen[c.name] {
			t.Fatalf("duplicate case name %q", c.name)
		}
		seen[c.name] = true
		t.Run(c.name, func(t *testing.T) {
			s := c.strategy
			if s == 0 {
				s = text
			}
			got, ok, hunks, err := Merger{}.Merge3(s, []byte(c.base), []byte(c.target), []byte(c.draft))
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if c.conflict {
				if ok {
					t.Fatalf("want conflict, got clean %q", got)
				}
				if got != nil {
					t.Errorf("merged = %q on conflict, want nil", got)
				}
				if c.hunks != nil {
					if len(c.hunks) == 0 && len(hunks) == 0 {
						return
					}
					if !reflect.DeepEqual(hunks, c.hunks) {
						t.Errorf("hunks:\n got %+v\nwant %+v", hunks, c.hunks)
					}
				} else if c.nHunks > 0 && len(hunks) != c.nHunks {
					t.Errorf("got %d hunks, want %d: %+v", len(hunks), c.nHunks, hunks)
				}
				checkHunks(t, c.base, c.target, c.draft, hunks)
				return
			}
			if !ok {
				t.Fatalf("want clean %q, got conflict %+v", c.want, hunks)
			}
			if string(got) != c.want {
				t.Errorf("merged:\n got %q\nwant %q", got, c.want)
			}
			if got == nil {
				t.Errorf("merged is nil on success")
			}
			// Swapping target and draft never changes whether it conflicts,
			// and for every strategy but append not the result either.
			got2, ok2, _, _ := Merger{}.Merge3(s, []byte(c.base), []byte(c.draft), []byte(c.target))
			if !ok2 {
				t.Errorf("swapped sides conflict")
			} else if !c.skipSymmetricContent && !bytes.Equal(got, got2) {
				t.Errorf("swapped sides merged to %q, want %q", got2, got)
			}
		})
	}
}

// checkHunks verifies that each hunk's ranges lie inside the files and that
// its text is exactly those lines.
func checkHunks(t *testing.T, base, target, draft string, hunks []core.Hunk) {
	t.Helper()
	prev := [3]int{0, 0, 0}
	for i, h := range hunks {
		for j, side := range []struct {
			content string
			r       core.LineRange
			text    string
		}{{base, h.BaseLines, h.Base}, {target, h.TargetLines, h.Target}, {draft, h.DraftLines, h.Draft}} {
			lines := splitLines([]byte(side.content))
			if side.r.From < 1 || side.r.To < side.r.From-1 || side.r.To > len(lines) {
				t.Fatalf("hunk %d side %d range %+v outside %d lines", i, j, side.r, len(lines))
			}
			if side.r.From <= prev[j] {
				t.Fatalf("hunk %d side %d range %+v overlaps the previous hunk", i, j, side.r)
			}
			prev[j] = side.r.To
			if !h.Truncated && side.text != joinLines(lines[side.r.From-1:side.r.To]) {
				t.Fatalf("hunk %d side %d text %q does not match lines %+v", i, j, side.text, side.r)
			}
		}
	}
}

func TestMerge3UnknownStrategy(t *testing.T) {
	for _, s := range []core.Strategy{0, 7, -1, 100} {
		if _, ok, _, err := (Merger{}).Merge3(s, nil, []byte("a"), []byte("b")); err == nil || ok {
			t.Errorf("strategy %d: err = %v, ok = %v; want an error", s, err, ok)
		}
	}
}

func TestMerge3DoesNotAliasInputs(t *testing.T) {
	base, target, draft := []byte("a\n"), []byte("b\n"), []byte("a\n")
	got, ok, _, _ := Merger{}.Merge3(text, base, target, draft)
	if !ok {
		t.Fatal("conflict")
	}
	got[0] = 'X'
	if target[0] != 'b' {
		t.Fatal("merged result shares memory with target")
	}
}

func TestMerge3NilAndEmptyAreTheSame(t *testing.T) {
	a, okA, _, _ := Merger{}.Merge3(text, nil, []byte("x\n"), nil)
	b, okB, _, _ := Merger{}.Merge3(text, []byte{}, []byte("x\n"), []byte{})
	if !okA || !okB || !bytes.Equal(a, b) {
		t.Fatalf("nil and empty differ: %q %v / %q %v", a, okA, b, okB)
	}
	e, ok, _, _ := Merger{}.Merge3(text, []byte("x\n"), nil, nil)
	if !ok || e == nil || len(e) != 0 {
		t.Fatalf("both deleted: got %q %v, want empty non-nil", e, ok)
	}
}

func TestMerge3TruncatesLongHunks(t *testing.T) {
	big := strings.Repeat("x", HunkTextLimit)
	_, ok, hunks, _ := Merger{}.Merge3(text, []byte(ls("a")), []byte(ls(big+"1")), []byte(ls(big+"2")))
	if ok || len(hunks) != 1 {
		t.Fatalf("want one conflict hunk, got ok=%v %d hunks", ok, len(hunks))
	}
	h := hunks[0]
	if !h.Truncated || h.Base != "" || h.Target != "" || h.Draft != "" {
		t.Fatalf("hunk not truncated: truncated=%v len=%d/%d/%d", h.Truncated, len(h.Base), len(h.Target), len(h.Draft))
	}
	if h.BaseLines != lr(1, 1) || h.TargetLines != lr(1, 1) || h.DraftLines != lr(1, 1) {
		t.Fatalf("ranges lost when truncated: %+v", h)
	}
}

func TestMerge3Changelog(t *testing.T) {
	// Acceptance 11: two drafts each add a line at the end of CHANGELOG.md.
	base := []byte("# Changelog\n\n- v0.1 started\n")
	a := []byte("# Changelog\n\n- v0.1 started\n- add merge engine\n")
	b := []byte("# Changelog\n\n- v0.1 started\n- add cli\n")
	got, ok, _, err := Merger{}.Merge3(core.StrategyAppend, base, a, b)
	if err != nil || !ok {
		t.Fatalf("append conflict: %v", err)
	}
	if want := "# Changelog\n\n- v0.1 started\n- add merge engine\n- add cli\n"; string(got) != want {
		t.Fatalf("got %q want %q", got, want)
	}
	// The second draft then rebases onto the merged file and appends again.
	c := append(clone(base), "- add docs\n"...)
	got2, ok, _, _ := Merger{}.Merge3(core.StrategyAppend, base, got, c)
	if !ok || string(got2) != string(got)+"- add docs\n" {
		t.Fatalf("second append: ok=%v %q", ok, got2)
	}
	// Under text the same edits conflict.
	if _, ok, _, _ := (Merger{}).Merge3(text, base, a, b); ok {
		t.Fatal("text strategy merged two appends at the same place")
	}
}

func TestIsText(t *testing.T) {
	for in, want := range map[string]bool{
		"":            true,
		"hello\n":     true,
		"中文\r\n":      true,
		"a\x00b":      false,
		"\xff\xfe":    false,
		"\xc3":        false, // truncated UTF-8 sequence
		"tab\there\n": true,
	} {
		if got := IsText([]byte(in)); got != want {
			t.Errorf("IsText(%q) = %v, want %v", in, got, want)
		}
	}
}
