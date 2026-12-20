package merge

import (
	"bytes"
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// The json strategy (design 7.5): a three-way merge by object key.
//
//   - Objects merge key by key: a key changed on one side takes that side; a
//     key changed to the same value on both sides is fine; a key changed to
//     different values, added on both sides with different values, or deleted
//     on one side and changed on the other is a conflict at that key's path.
//     Objects changed on both sides are merged recursively. A key both sides
//     added, as two different objects, is a conflict and is not merged
//     inside: with no base there is nothing to merge against (on purpose,
//     conservative).
//   - Arrays whose field is listed in MergeOptions.ArrayKeys are aligned by
//     that key field and merged element by element (adding and removing
//     elements also goes by key). Any other array, or a keyed one whose
//     elements are not all objects with a unique string or number key, is a
//     single value: changed differently on both sides means a conflict.
//   - Scalars are compared by value: strings decoded, numbers, true, false
//     and null by their text. Numbers are written back as they were written.
//
// Object members keep target's order; keys the draft added go after the
// draft key before them that target also has (or first). Key order carries
// no meaning, so a reordering by the draft alone is not kept. Keyed array
// elements are ordered the same way, except that element order does carry
// meaning: when only the draft moved elements (the elements both base and
// the draft have are in a different order), the draft's order is used and
// target's new elements go after the target element before them; when both
// sides moved elements and the elements they share end up in a different
// order, the whole array is a conflict. An element both sides added (same
// key, same value) at different places goes where the leading side has it,
// target's unless only the draft moved elements: on purpose, adding is not
// moving, and target is what is already there.
//
// Output bytes: a value taken unchanged from target is copied from target
// byte for byte, whatever its layout, and so is whatever precedes and
// follows the top-level value. A merged object or array is target's, edited
// in place: members target has keep target's text around them (indentation,
// the text between key and value, blank lines, the text between members),
// and only members that are new or moved get separators borrowed from their
// neighbours. This holds where target only relaid out what the draft
// changed, too: the draft's changes are made on target's text. Other values
// taken from the draft are copied from the draft byte for byte when the
// draft is written in the same style as target (see jstyle); otherwise they
// are rewritten in target's style: indent unit (or compact), the text
// between key and value, line endings (those of the target object or array
// the value goes into; at the top level, target's first line ending). A
// separator borrowed in leading-comma style ("\n  , ") keeps its comma after
// the line break. When target or the draft is
// byte-identical to base, or the two are identical (Merge3With), or the
// merged value is one side's whole top-level value, that side's bytes are
// returned as is.
//
// If any side is not valid JSON, has a top-level value that is not an object
// or an array, or has an object with a duplicate key, or the three sides
// together have more than maxJSONNodes values, the merge falls back to the
// line-based text merge. So does a clean merge whose written output is not
// valid JSON or does not parse back to the merged value (a last check; see
// writtenAs).
//
// Each conflict is one hunk: the lines the conflicting member (key and value,
// or array element) spans in each side. A side where it is absent has an
// empty range before the line of the enclosing object's or array's closing
// bracket. core.Hunk has no field for the JSON path (adding one changes the
// shared contract); jsonConflict keeps it for tests and a later change.

// maxJSONNodes caps the values parsed across base, target and draft. A
// parsed value costs on the order of 150 bytes, so 2M values is a few
// hundred MB; past it the merge falls back to the text merge, which only
// holds lines. A side is at most MaxTextBytes, and a dense array such as
// [1,1,1,...] has a value every two bytes, so without the cap three 8 MiB
// sides could need about 12M nodes. A variable so tests can lower it.
var maxJSONNodes = 2_000_000

// MergeOptions are the per-rule settings Merge3With uses.
type MergeOptions struct {
	// ArrayKeys maps an array field name (at any depth) to the field that
	// identifies its elements, as in .hum/merge.yaml array_keys (json only).
	ArrayKeys map[string]string
}

// MergeOptions returns the merge options of a rule.
func (o RuleOptions) MergeOptions() MergeOptions {
	return MergeOptions{ArrayKeys: o.ArrayKeys}
}

type jkind uint8

const (
	jScalar jkind = iota // number, true, false, null
	jString
	jObject
	jArray
)

// Which document a parsed node comes from; merged nodes have sideMerged.
const (
	sideMerged uint8 = iota
	sideBase
	sideTarget
	sideDraft
)

// jnode is a parsed JSON value. Nodes built by the merge reuse the parsed
// nodes of the sides they came from, have no positions and have mi set.
type jnode struct {
	kind   jkind
	side   uint8
	raw    []byte         // jScalar, jString: the literal as written
	keys   []string       // jObject: decoded keys
	keyRaw [][]byte       // jObject: key literals as written
	vals   []*jnode       // jObject values, jArray elements
	idx    map[string]int // jObject: key -> index
	start  int            // value span [start, end) in the source
	end    int
	mstart int // start of the member (its key) in the parent object, else start
	keyEnd int // end of the key literal of a member, else -1
	// inline: written on one line in a document that is not all on one
	// line; such values are written back on one line.
	inline bool
	mi     *mergeInfo // merged objects and arrays only
}

// mergeInfo ties a merged object or array to target's: orig is target's
// node, and oidx[i] is the index in orig.vals of output member i, or -1 for
// a member target does not have.
type mergeInfo struct {
	orig *jnode
	oidx []int
}

func (n *jnode) get(k string) *jnode {
	if i, ok := n.idx[k]; ok {
		return n.vals[i]
	}
	return nil
}

type jparser struct {
	s    []byte
	side uint8
	i    int
	nl   int // newlines seen
	dup  bool
}

// parseJSONDoc parses a document that is valid JSON with an object or array
// at the top and no duplicate keys; ok=false otherwise.
func parseJSONDoc(s []byte, side uint8) (*jnode, bool) {
	if !json.Valid(s) {
		return nil, false
	}
	p := &jparser{s: s, side: side}
	p.ws()
	n := p.value()
	if p.dup || (n.kind != jObject && n.kind != jArray) {
		return nil, false
	}
	if n.inline {
		clearInline(n) // a one-line document says nothing about layout
	}
	return n, true
}

func clearInline(n *jnode) {
	n.inline = false
	for _, v := range n.vals {
		clearInline(v)
	}
}

func (p *jparser) ws() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case '\n':
			p.nl++
			p.i++
		case ' ', '\t', '\r':
			p.i++
		default:
			return
		}
	}
}

// str skips a string literal; the input is known to be valid.
func (p *jparser) str() {
	p.i++
	for p.s[p.i] != '"' {
		if p.s[p.i] == '\\' {
			p.i++
		}
		p.i++
	}
	p.i++
}

// value parses the value at p.i; the input is known to be valid JSON.
func (p *jparser) value() *jnode {
	start, nl := p.i, p.nl
	n := &jnode{side: p.side, start: start, mstart: start, keyEnd: -1}
	switch p.s[p.i] {
	case '{':
		n.kind = jObject
		p.i++
		p.ws()
		if p.s[p.i] == '}' {
			p.i++
			break
		}
		n.idx = map[string]int{}
		for {
			ks := p.i
			p.str()
			ke := p.i
			p.ws()
			p.i++ // ':'
			p.ws()
			v := p.value()
			v.mstart, v.keyEnd = ks, ke
			kraw := p.s[ks:ke]
			key := decodeJSONString(kraw)
			if _, dup := n.idx[key]; dup {
				p.dup = true
			}
			n.idx[key] = len(n.keys)
			n.keys = append(n.keys, key)
			n.keyRaw = append(n.keyRaw, kraw)
			n.vals = append(n.vals, v)
			p.ws()
			if p.s[p.i] == ',' {
				p.i++
				p.ws()
				continue
			}
			p.i++ // '}'
			break
		}
	case '[':
		n.kind = jArray
		p.i++
		p.ws()
		if p.s[p.i] == ']' {
			p.i++
			break
		}
		for {
			n.vals = append(n.vals, p.value())
			p.ws()
			if p.s[p.i] == ',' {
				p.i++
				p.ws()
				continue
			}
			p.i++ // ']'
			break
		}
	case '"':
		n.kind = jString
		p.str()
		n.raw = p.s[start:p.i]
	default:
		n.kind = jScalar
		for p.i < len(p.s) && strings.IndexByte(",]} \t\r\n", p.s[p.i]) < 0 {
			p.i++
		}
		n.raw = p.s[start:p.i]
	}
	n.end = p.i
	// {} and [] are always on one line; that says nothing about layout.
	n.inline = p.nl == nl && (n.kind == jScalar || n.kind == jString || len(n.vals) > 0)
	return n
}

func decodeJSONString(raw []byte) string {
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw[1 : len(raw)-1])
	}
	var s string
	_ = json.Unmarshal(raw, &s) // raw is a valid string literal
	return s
}

// jeq reports whether a and b are the same JSON value; nil is an absent value.
// Object key order does not matter, array order does.
func jeq(a, b *jnode) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil || a.kind != b.kind {
		return false
	}
	switch a.kind {
	case jScalar:
		return bytes.Equal(a.raw, b.raw)
	case jString:
		return bytes.Equal(a.raw, b.raw) || decodeJSONString(a.raw) == decodeJSONString(b.raw)
	case jObject:
		if len(a.keys) != len(b.keys) {
			return false
		}
		for i, k := range a.keys {
			if !jeq(a.vals[i], b.get(k)) {
				return false
			}
		}
		return true
	default:
		if len(a.vals) != len(b.vals) {
			return false
		}
		for i := range a.vals {
			if !jeq(a.vals[i], b.vals[i]) {
				return false
			}
		}
		return true
	}
}

// jsonConflict is one conflicting value: its path, the node on each side
// (nil where absent) and the enclosing object or array on each side (nil at
// the top level).
type jsonConflict struct {
	path       string
	b, t, d    *jnode
	pb, pt, pd *jnode
}

type jmerger struct {
	arrayKeys map[string]string
	conflicts []jsonConflict
}

// merge merges one value present on at least one side. field is the object
// key the value sits under ("" for array elements and the top level). A nil
// result means the value is gone, or a conflict was recorded.
//
// A value neither side changed is target's node, so it is written back with
// target's bytes. A value only the draft changed is the draft's node, except
// that an object or keyed array that is one on all three sides is merged
// inside anyway: the result is the draft's value, but built on target's node,
// so what the draft left alone keeps target's bytes even where target only
// reformatted it (nothing inside can conflict, target changed nothing).
func (m *jmerger) merge(path, field string, b, t, d, pb, pt, pd *jnode) *jnode {
	onlyDraft := false
	switch {
	case jeq(d, b), jeq(t, d):
		return t
	case jeq(t, b):
		onlyDraft = true
	}
	// Only a value present on all three sides is merged inside. A key both
	// sides added (b == nil) with two different objects is a conflict at
	// that key, not merged key by key: there is no common ancestor, and
	// treating it as an empty object would silently combine two unrelated
	// values. This is on purpose, conservative.
	if b != nil && t != nil && d != nil {
		if b.kind == jObject && t.kind == jObject && d.kind == jObject {
			return m.object(path, b, t, d)
		}
		if b.kind == jArray && t.kind == jArray && d.kind == jArray && field != "" {
			if kf, ok := m.arrayKeys[field]; ok {
				if out, ok := m.keyed(path, kf, b, t, d, pb, pt, pd); ok {
					return out
				}
			}
		}
	}
	if onlyDraft {
		return d
	}
	m.conflicts = append(m.conflicts, jsonConflict{path: path, b: b, t: t, d: d, pb: pb, pt: pt, pd: pd})
	return nil
}

// union lists target's ids, then the draft's not in target, then the base's
// in neither.
func union(b, t, d []string) []string {
	seen := make(map[string]bool, len(t)+len(d))
	out := make([]string, 0, len(t)+len(d))
	for _, ids := range [][]string{t, d, b} {
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

// mergeOrder orders the ids kept: the leading side's order (tIDs, usually
// target's), with ids only the other side (dIDs) has placed after the
// nearest id before them that the leading side also has. An id both sides
// have keeps the leading side's place, also when both added it (see the top
// of this file).
func mergeOrder(tIDs, dIDs []string, kept map[string]bool) []string {
	tPos := make(map[string]int, len(tIDs))
	for i, id := range tIDs {
		tPos[id] = i
	}
	after := map[int][]string{}
	anchor := -1
	for _, id := range dIDs {
		if i, ok := tPos[id]; ok {
			anchor = i
		} else if kept[id] {
			after[anchor] = append(after[anchor], id)
		}
	}
	out := make([]string, 0, len(kept))
	out = append(out, after[-1]...)
	for i, id := range tIDs {
		if kept[id] {
			out = append(out, id)
		}
		out = append(out, after[i]...)
	}
	return out
}

func (m *jmerger) object(path string, b, t, d *jnode) *jnode {
	vals := map[string]*jnode{}
	raws := map[string][]byte{}
	kept := map[string]bool{}
	for _, k := range union(b.keys, t.keys, d.keys) {
		v := m.merge(path+jsonKeyPath(k), k, b.get(k), t.get(k), d.get(k), b, t, d)
		if v == nil {
			continue
		}
		vals[k], kept[k] = v, true
		if i, ok := t.idx[k]; ok {
			raws[k] = t.keyRaw[i]
		} else {
			raws[k] = d.keyRaw[d.idx[k]]
		}
	}
	order := mergeOrder(t.keys, d.keys, kept)
	mi := &mergeInfo{orig: t, oidx: make([]int, len(order))}
	out := &jnode{kind: jObject, idx: make(map[string]int, len(order)), keyEnd: -1, inline: t.inline, mi: mi}
	for i, k := range order {
		out.idx[k] = i
		out.keys = append(out.keys, k)
		out.keyRaw = append(out.keyRaw, raws[k])
		out.vals = append(out.vals, vals[k])
		mi.oidx[i] = -1
		if j, ok := t.idx[k]; ok {
			mi.oidx[i] = j
		}
	}
	return out
}

// shared lists the ids of a that b also has, in a's order.
func shared(a, b []string) []string {
	in := make(map[string]bool, len(b))
	for _, id := range b {
		in[id] = true
	}
	out := make([]string, 0, min(len(a), len(b)))
	for _, id := range a {
		if in[id] {
			out = append(out, id)
		}
	}
	return out
}

// sameOrder reports whether the ids a and b share are in the same order.
func sameOrder(a, b []string) bool {
	return slices.Equal(shared(a, b), shared(b, a))
}

// keyedArray is an array whose elements are objects with a unique key.
type keyedArray struct {
	ids  []string
	raw  map[string][]byte // id -> key literal
	elem map[string]*jnode
	pos  map[string]int // id -> index in the array
}

func indexArray(a *jnode, kf string) (keyedArray, bool) {
	ka := keyedArray{raw: map[string][]byte{}, elem: map[string]*jnode{}, pos: map[string]int{}}
	for _, e := range a.vals {
		if e.kind != jObject {
			return ka, false
		}
		kv := e.get(kf)
		if kv == nil {
			return ka, false
		}
		var id string
		switch kv.kind {
		case jString:
			id = "s" + decodeJSONString(kv.raw)
		case jScalar:
			if c := kv.raw[0]; c != '-' && (c < '0' || c > '9') {
				return ka, false // true, false, null
			}
			id = "n" + string(kv.raw)
		default:
			return ka, false
		}
		if _, dup := ka.elem[id]; dup {
			return ka, false
		}
		ka.pos[id] = len(ka.ids)
		ka.ids = append(ka.ids, id)
		ka.raw[id] = kv.raw
		ka.elem[id] = e
	}
	return ka, true
}

// keyed merges a keyed array element by element. ok=false means it is not
// keyed on every side and is compared whole; a nil result with ok=true means
// a conflict was recorded.
func (m *jmerger) keyed(path, kf string, b, t, d, pb, pt, pd *jnode) (*jnode, bool) {
	kb, ok1 := indexArray(b, kf)
	kt, ok2 := indexArray(t, kf)
	kd, ok3 := indexArray(d, kf)
	if !ok1 || !ok2 || !ok3 {
		return nil, false
	}
	// Element order: a side moved elements when the ones it shares with base
	// are in a different order. Both moved, differently: one conflict for the
	// whole array (element conflicts inside it would only repeat it).
	tMoved, dMoved := !sameOrder(kb.ids, kt.ids), !sameOrder(kb.ids, kd.ids)
	if tMoved && dMoved && !sameOrder(kt.ids, kd.ids) {
		m.conflicts = append(m.conflicts, jsonConflict{path: path, b: b, t: t, d: d, pb: pb, pt: pt, pd: pd})
		return nil, true
	}
	vals := map[string]*jnode{}
	kept := map[string]bool{}
	for _, id := range union(kb.ids, kt.ids, kd.ids) {
		raw := kt.raw[id]
		if raw == nil {
			raw = kd.raw[id]
		}
		if raw == nil {
			raw = kb.raw[id]
		}
		// $.scopes[id="a"]: the element whose key field has this value.
		p := path + "[" + kf + "=" + string(raw) + "]"
		v := m.merge(p, "", kb.elem[id], kt.elem[id], kd.elem[id], b, t, d)
		if v != nil {
			vals[id], kept[id] = v, true
		}
	}
	order := mergeOrder(kt.ids, kd.ids, kept)
	if dMoved && !tMoved {
		order = mergeOrder(kd.ids, kt.ids, kept)
	}
	mi := &mergeInfo{orig: t, oidx: make([]int, len(order))}
	out := &jnode{kind: jArray, keyEnd: -1, inline: t.inline, mi: mi}
	for i, id := range order {
		out.vals = append(out.vals, vals[id])
		mi.oidx[i] = -1
		if j, ok := kt.pos[id]; ok {
			mi.oidx[i] = j
		}
	}
	return out, true
}

// jsonKeyPath is ".k" for an identifier-like key, else `["k"]`.
func jsonKeyPath(k string) string {
	ident := k != ""
	for i, c := range k {
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && c >= '0' && c <= '9') {
			ident = false
			break
		}
	}
	if ident {
		return "." + k
	}
	q, _ := json.Marshal(k)
	return "[" + string(q) + "]"
}

// jstyle is how target is written.
type jstyle struct {
	nl      string // line ending: that of the first line break
	lead    string // indentation of the line the top-level value starts on
	indent  string // one level
	colon   string // between a key and its value
	comma   string // between members written on one line
	compact bool   // the whole document on one line
	// leadComma: the first separator that spans lines has its comma after
	// the line break ("\n  , "); it is that separator's text from the comma
	// on (", "), else "".
	leadComma string
}

func detectStyle(src []byte, root *jnode) jstyle {
	st := jstyle{nl: lineEnding(src), indent: "  ", colon: ": ", comma: ","}
	if st.nl == "" {
		st.nl = "\n"
	}
	if sep := firstBrokenSep(src, root); sep != nil {
		if c := bytes.IndexByte(sep, ','); c > bytes.LastIndexByte(sep, '\n') {
			st.leadComma = string(sep[c:])
		}
	}
	ls := bytes.LastIndexByte(src[:root.start], '\n') + 1
	if lead := src[ls:root.start]; isBlank(lead) {
		st.lead = string(lead)
	}
	st.compact = bytes.IndexByte(src[root.start:root.end], '\n') < 0
	if st.compact {
		st.colon = ":"
	} else if len(root.vals) > 0 {
		ms := root.vals[0].mstart
		ws := src[bytes.LastIndexByte(src[:ms], '\n')+1 : ms]
		if isBlank(ws) && strings.HasPrefix(string(ws), st.lead) {
			st.indent = string(ws)[len(st.lead):]
		}
	}
	if m := firstMember(root); m != nil {
		if sep := src[m.keyEnd:m.start]; bytes.IndexByte(sep, '\n') < 0 && bytes.IndexByte(sep, '\r') < 0 {
			st.colon = string(sep)
		}
	}
	st.comma = ","
	if !st.compact {
		st.comma = ", "
	}
	if c := firstPair(root, st.compact); c != nil {
		if sep := src[c.vals[0].end:c.vals[1].mstart]; bytes.IndexByte(sep, '\n') < 0 && bytes.IndexByte(sep, '\r') < 0 {
			st.comma = string(sep)
		}
	}
	return st
}

// lineEnding is the line ending of the first line break in b ("\r\n" or
// "\n"), or "" when b has none. A document with mixed line endings is taken
// to use its first one.
func lineEnding(b []byte) string {
	i := bytes.IndexByte(b, '\n')
	switch {
	case i < 0:
		return ""
	case i > 0 && b[i-1] == '\r':
		return "\r\n"
	}
	return "\n"
}

// firstBrokenSep is the first text between two members (in n, then inside
// its members, in order) that has a line break, or nil.
func firstBrokenSep(src []byte, n *jnode) []byte {
	for i := 0; i+1 < len(n.vals); i++ {
		if sep := src[n.vals[i].end:n.vals[i+1].mstart]; bytes.IndexByte(sep, '\n') >= 0 {
			return sep
		}
	}
	for _, v := range n.vals {
		if sep := firstBrokenSep(src, v); sep != nil {
			return sep
		}
	}
	return nil
}

// joinSep is the separator sep between two members with any blank lines
// dropped: the text after its last line break, with the comma and that line
// break before it. A separator whose comma comes after the line break
// (leading-comma style, "\n  , ") keeps its comma where it is: putting one
// before the line break too would make two.
func joinSep(sep []byte) []byte {
	q := bytes.LastIndexByte(sep, '\n')
	if q < 0 {
		return sep
	}
	nl := "\n"
	if q > 0 && sep[q-1] == '\r' {
		nl = "\r\n"
	}
	if bytes.IndexByte(sep, ',') > q {
		return append([]byte(nl), sep[q+1:]...)
	}
	return append([]byte(","+nl), sep[q+1:]...)
}

func isBlank(b []byte) bool {
	for _, c := range b {
		if c != ' ' && c != '\t' {
			return false
		}
	}
	return true
}

// firstMember is the first object member in document order.
func firstMember(n *jnode) *jnode {
	if n.kind == jObject && len(n.vals) > 0 {
		return n.vals[0]
	}
	for _, v := range n.vals {
		if m := firstMember(v); m != nil {
			return m
		}
	}
	return nil
}

// firstPair is the first object or array on one line with two or more
// members (in a one-line document, any).
func firstPair(n *jnode, compact bool) *jnode {
	if len(n.vals) >= 2 && (compact || n.inline) {
		return n
	}
	for _, v := range n.vals {
		if c := firstPair(v, compact); c != nil {
			return c
		}
	}
	return nil
}

// jwriter writes the merged tree (see the top of this file).
type jwriter struct {
	st            jstyle // target's style, for values rewritten
	target, draft []byte
	draftVerbatim bool // the draft is in target's style: copy its values
	// nl is the line ending values are rewritten with: that of the target
	// node they are written into (see splice), else st.nl.
	nl  string
	buf bytes.Buffer
}

// value writes n at nesting depth; oneLine is set inside a value written on
// one line.
func (w *jwriter) value(n *jnode, depth int, oneLine bool) {
	switch {
	case n.side == sideTarget:
		w.buf.Write(w.target[n.start:n.end])
	case n.side == sideDraft && w.draftVerbatim:
		w.buf.Write(w.draft[n.start:n.end])
	case n.mi != nil && len(n.mi.orig.vals) > 0 && len(n.vals) > 0:
		w.splice(n, depth)
	default:
		w.restyle(n, depth, oneLine)
	}
}

// splice writes a merged object or array as target's node edited in place:
// target's text before the first member and after the last, each member
// target has with target's text from its key to its value, and between two
// members target's text between them when they are next to each other in
// target. Elsewhere the separator is borrowed: the one before the member in
// target, else the one after the member before it, else target's first
// separator without blank lines (with one member: target's one-line
// separator, or for a node on several lines a comma and the line break and
// indent before that member; in a leading-comma document, the line break and
// indent, then the comma). Separators in leading-comma style ("\n  , ") keep
// their comma after the line break (see joinSep). Values rewritten inside
// the node get the node's line ending.
func (w *jwriter) splice(n *jnode, depth int) {
	src, orig, oidx := w.target, n.mi.orig, n.mi.oidx
	tv := orig.vals
	last := len(tv) - 1
	oneLine := bytes.IndexByte(src[orig.start:orig.end], '\n') < 0
	if nl := lineEnding(src[orig.start:orig.end]); nl != "" {
		defer func(old string) { w.nl = old }(w.nl)
		w.nl = nl
	}
	prefix := src[orig.start:tv[0].mstart]
	sepAfter := func(j int) []byte { return src[tv[j].end:tv[j+1].mstart] }
	// defSep: target's first separator, or the text before its only member,
	// with a comma and less any blank lines.
	var defSep []byte
	switch {
	case last > 0:
		defSep = joinSep(sepAfter(0))
	case !oneLine && bytes.IndexByte(prefix, '\n') >= 0:
		// prefix has no comma: joinSep puts one before the break (",\n  ").
		defSep = joinSep(prefix[1:])
		if w.st.leadComma != "" {
			// After the indent instead: "\n  , ".
			defSep = append(defSep[1:len(defSep):len(defSep)], w.st.leadComma...)
		}
	default:
		defSep = []byte(w.st.comma)
	}
	// The first member is not target's first: keep the line break before the
	// first member, then the member's own indentation. In leading-comma style
	// the text before the member holds its comma; target's own first member's
	// layout is kept then.
	if j := oidx[0]; j > 0 {
		s := sepAfter(j - 1)
		p, q := bytes.LastIndexByte(prefix, '\n'), bytes.LastIndexByte(s, '\n')
		if p >= 0 && q >= 0 && bytes.IndexByte(s, ',') < q {
			prefix = append(prefix[:p:p], s[q:]...)
		}
	}
	w.buf.Write(prefix)
	near := 0 // the target member written last
	for i, v := range n.vals {
		j := oidx[i]
		if i > 0 {
			pj := oidx[i-1]
			switch {
			case pj >= 0 && j == pj+1:
				w.buf.Write(sepAfter(pj))
			case j > 0:
				w.buf.Write(sepAfter(j - 1))
			case pj >= 0 && pj < last:
				w.buf.Write(sepAfter(pj))
			default:
				w.buf.Write(defSep)
			}
		}
		if n.kind == jObject {
			if j >= 0 {
				w.buf.Write(src[tv[j].mstart:tv[j].start])
				near = j
			} else {
				// A new key: the text between key and value of the target
				// member written before it (or target's first member).
				w.buf.Write(n.keyRaw[i])
				if c := src[tv[near].keyEnd:tv[near].start]; bytes.IndexByte(c, '\n') < 0 {
					w.buf.Write(c)
				} else {
					w.buf.WriteString(w.st.colon)
				}
			}
		}
		w.value(v, depth+1, oneLine)
	}
	w.buf.Write(src[tv[last].end:orig.end])
}

// restyle writes n in target's style.
func (w *jwriter) restyle(n *jnode, depth int, oneLine bool) {
	st, buf := &w.st, &w.buf
	switch n.kind {
	case jScalar, jString:
		buf.Write(n.raw)
		return
	}
	oneLine = oneLine || st.compact || n.inline
	open, closeCh := byte('['), byte(']')
	if n.kind == jObject {
		open, closeCh = '{', '}'
	}
	buf.WriteByte(open)
	if len(n.vals) == 0 {
		buf.WriteByte(closeCh)
		return
	}
	newline := func(d int) {
		buf.WriteString(w.nl)
		buf.WriteString(st.lead)
		for i := 0; i < d; i++ {
			buf.WriteString(st.indent)
		}
	}
	for i, v := range n.vals {
		if i > 0 {
			if oneLine {
				buf.WriteString(st.comma)
			} else {
				buf.WriteByte(',')
			}
		}
		if !oneLine {
			newline(depth + 1)
		}
		if n.kind == jObject {
			buf.Write(n.keyRaw[i])
			buf.WriteString(st.colon)
		}
		w.value(v, depth+1, oneLine)
	}
	if !oneLine {
		newline(depth)
	}
	buf.WriteByte(closeCh)
}

// jsrc maps byte offsets of one side to lines.
type jsrc struct {
	b      []byte
	starts []int // offset of each line
}

func newJSrc(b []byte) jsrc {
	s := jsrc{b: b, starts: []int{0}}
	for i, c := range b {
		if c == '\n' && i+1 < len(b) {
			s.starts = append(s.starts, i+1)
		}
	}
	return s
}

// line is the 1-based line of offset off.
func (s jsrc) line(off int) int {
	return sort.Search(len(s.starts), func(i int) bool { return s.starts[i] > off })
}

// span is the line range and text of node n (or, when n is absent, an empty
// range before the closing bracket of parent).
func (s jsrc) span(n, parent *jnode) (core.LineRange, string) {
	if n == nil {
		if parent == nil {
			return core.LineRange{From: 1, To: 0}, ""
		}
		l := s.line(parent.end - 1)
		return core.LineRange{From: l, To: l - 1}, ""
	}
	from, to := s.line(n.mstart), s.line(n.end-1)
	end := len(s.b)
	if to < len(s.starts) {
		end = s.starts[to]
	}
	return core.LineRange{From: from, To: to}, string(s.b[s.starts[from-1]:end])
}

// mergeJSON is the json strategy. done=false means a side could not be
// parsed and the caller should fall back to the text merge.
func mergeJSON(opts MergeOptions, base, target, draft []byte) (out []byte, ok bool, hunks []core.Hunk, conflicts []jsonConflict, done bool) {
	for _, s := range [][]byte{base, target, draft} {
		if len(s) > MaxTextBytes {
			return nil, false, nil, nil, false
		}
	}
	if countJSONValues(base)+countJSONValues(target)+countJSONValues(draft) > maxJSONNodes {
		return nil, false, nil, nil, false
	}
	rb, ok1 := parseJSONDoc(base, sideBase)
	rt, ok2 := parseJSONDoc(target, sideTarget)
	rd, ok3 := parseJSONDoc(draft, sideDraft)
	if !ok1 || !ok2 || !ok3 {
		return nil, false, nil, nil, false
	}
	m := &jmerger{arrayKeys: opts.ArrayKeys}
	res := m.merge("$", "", rb, rt, rd, nil, nil, nil)
	if len(m.conflicts) > 0 {
		sb, st, sd := newJSrc(base), newJSrc(target), newJSrc(draft)
		for _, c := range m.conflicts {
			var h core.Hunk
			h.BaseLines, h.Base = sb.span(c.b, c.pb)
			h.TargetLines, h.Target = st.span(c.t, c.pt)
			h.DraftLines, h.Draft = sd.span(c.d, c.pd)
			if len(h.Base)+len(h.Target)+len(h.Draft) > HunkTextLimit {
				h.Base, h.Target, h.Draft, h.Truncated = "", "", "", true
			}
			hunks = append(hunks, h)
		}
		return nil, false, hunks, m.conflicts, true
	}
	switch res {
	case rt:
		return target, true, nil, nil, true
	case rd:
		return draft, true, nil, nil, true
	}
	// An empty top-level {} or [] says nothing about layout: then the style
	// comes from base, or else the draft.
	st := detectStyle(target, rt)
	switch {
	case len(rt.vals) > 0:
	case len(rb.vals) > 0:
		st = detectStyle(base, rb)
	case len(rd.vals) > 0:
		st = detectStyle(draft, rd)
	}
	w := &jwriter{st: st, target: target, draft: draft, draftVerbatim: detectStyle(draft, rd) == st, nl: st.nl}
	w.buf.Grow(len(target) + max(len(draft)-len(base), 0) + 64)
	w.buf.Write(target[:rt.start])
	w.value(res, 0, false)
	w.buf.Write(target[rt.end:])
	out = w.buf.Bytes()
	if testMangleJSON != nil {
		out = testMangleJSON(out)
	}
	if !writtenAs(out, res) {
		return nil, false, nil, nil, false
	}
	return out, true, nil, nil, true
}

// testMangleJSON, when set (tests only), edits the written output before it
// is checked, to exercise the fallback.
var testMangleJSON func([]byte) []byte

// writtenAs is the last check on the output: it must be valid JSON (with no
// duplicate key) that parses back to the merged value. The output is spliced
// from pieces of target's and the draft's text, so a layout the writer does
// not handle could produce text that is not that value; the merge then falls
// back to the text merge rather than return it.
func writtenAs(out []byte, res *jnode) bool {
	got, ok := parseJSONDoc(out, sideMerged) // json.Valid first, then parsed
	return ok && jeq(got, res)
}

// countJSONValues is an upper bound on the values in s, counted without
// parsing: one, plus one per comma and per opening bracket outside strings.
func countJSONValues(s []byte) int {
	n, inStr := 1, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case inStr && c == '\\':
			i++
		case c == '"':
			inStr = !inStr
		case !inStr && (c == ',' || c == '[' || c == '{'):
			n++
		}
	}
	return n
}
