package merge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// Property test for the json strategy (in the spirit of #103): random base,
// target and draft trees, written in random styles, checked against an
// independent reference merge, plus checks on the bytes of the output and on
// the hunk line ranges.

// propOpts are the array_keys of the property test: "items" by "id".
var propOpts = MergeOptions{ArrayKeys: map[string]string{"items": "id"}}

// propKeys are the object keys the generator uses: never "id" or "items",
// so an edit never touches an element's id or makes a new keyed array.
var propKeys = []string{"a", "b", "c", "d", "é", "键", "k\"q", "<&>", `a\b`, "tab\t"}

var propNumbers = []string{"1", "2", "2.50", "-3", "1e2", "-0", "0", "12345678901234567890", "-9007199254740993", "1E-7"}

var propStrings = []string{"x", "y", "z é", "<a&b>", "q\"t", "line\nbreak", " ", "😀"}

type absentT struct{}

var absent = absentT{}

// keyedList is a keyed array: its element ids in order, its elements by id.
type keyedList struct {
	ids  []string
	elem map[string]any
}

// keyedSet is a keyed array without its order.
type keyedSet map[string]any

// elemID is the id of a keyed array element, typed so 1 and "1" differ.
func elemID(e any) (string, bool) {
	m, ok := e.(map[string]any)
	if !ok {
		return "", false
	}
	switch id := m["id"].(type) {
	case json.Number:
		return "n" + string(id), true
	case string:
		return "s" + id, true
	}
	return "", false
}

// norm turns "items" arrays whose elements are all objects with a unique
// string or number id into keyedLists; any other array stays a []any.
func norm(v any, field string) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = norm(e, k)
		}
		return out
	case []any:
		if field == "items" {
			kl, ok := keyedList{elem: map[string]any{}}, true
			for _, e := range x {
				id, good := elemID(e)
				if _, dup := kl.elem[id]; !good || dup {
					ok = false
					break
				}
				kl.ids = append(kl.ids, id)
				kl.elem[id] = norm(e, "")
			}
			if ok {
				return kl
			}
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = norm(e, "")
		}
		return out
	}
	return v
}

// toSet drops the order of keyed arrays.
func toSet(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = toSet(e)
		}
		return out
	case keyedSet:
		out := make(keyedSet, len(x))
		for k, e := range x {
			out[k] = toSet(e)
		}
		return out
	case keyedList:
		out := make(keyedSet, len(x.elem))
		for k, e := range x.elem {
			out[k] = toSet(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = toSet(e)
		}
		return out
	}
	return v
}

func decodeAny(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	err := d.Decode(&v)
	return v, err
}

func decodeNorm(t *testing.T, b []byte, field string) any {
	t.Helper()
	v, err := decodeAny(b)
	if err != nil {
		t.Fatalf("decode %q: %v", b, err)
	}
	return norm(v, field)
}

// restrict lists a's ids that b also has, in a's order.
func restrict(a, b []string) []string {
	in := map[string]bool{}
	for _, id := range b {
		in[id] = true
	}
	var out []string
	for _, id := range a {
		if in[id] {
			out = append(out, id)
		}
	}
	return out
}

func sameRel(a, b []string) bool { return reflect.DeepEqual(restrict(a, b), restrict(b, a)) }

// refMerge is an independent reference for the json strategy on normalised
// values: the merged value (keyed arrays as keyedSets: their order is
// checked separately), or conflict=true.
func refMerge(b, t, d any) (any, bool) {
	eq := reflect.DeepEqual
	switch {
	case eq(d, b), eq(t, d):
		return t, false
	case eq(t, b):
		return d, false
	}
	merge := func(bm, tm, dm map[string]any) (map[string]any, bool) {
		out := map[string]any{}
		keys := map[string]bool{}
		for _, m := range []map[string]any{bm, tm, dm} {
			for k := range m {
				keys[k] = true
			}
		}
		get := func(m map[string]any, k string) any {
			if v, ok := m[k]; ok {
				return v
			}
			return absent
		}
		for k := range keys {
			v, c := refMerge(get(bm, k), get(tm, k), get(dm, k))
			if c {
				return nil, true
			}
			if v != absent {
				out[k] = v
			}
		}
		return out, false
	}
	if bm, ok := b.(map[string]any); ok {
		tm, ok1 := t.(map[string]any)
		dm, ok2 := d.(map[string]any)
		if ok1 && ok2 {
			return merge(bm, tm, dm)
		}
	}
	if bk, ok := b.(keyedList); ok {
		tk, ok1 := t.(keyedList)
		dk, ok2 := d.(keyedList)
		if ok1 && ok2 {
			if !sameRel(bk.ids, tk.ids) && !sameRel(bk.ids, dk.ids) && !sameRel(tk.ids, dk.ids) {
				return nil, true // both moved elements, differently
			}
			m, c := merge(bk.elem, tk.elem, dk.elem)
			if c {
				return nil, true
			}
			return keyedSet(m), false
		}
	}
	return nil, true
}

type propGen struct{ r *rand.Rand }

func (g *propGen) key() string { return propKeys[g.r.Intn(len(propKeys))] }

func (g *propGen) scalar() any {
	switch g.r.Intn(5) {
	case 0:
		return json.Number(propNumbers[g.r.Intn(len(propNumbers))])
	case 1:
		return propStrings[g.r.Intn(len(propStrings))]
	case 2:
		return g.r.Intn(2) == 0
	case 3:
		return nil
	}
	return []any{json.Number("1"), "t"}[:g.r.Intn(3)]
}

func (g *propGen) value(depth int) any {
	if depth >= 2 || g.r.Intn(3) > 0 {
		return g.scalar()
	}
	if g.r.Intn(3) == 0 {
		return g.items(1) // under a key other than "items": compared whole
	}
	return g.object(depth + 1)
}

func (g *propGen) object(depth int) map[string]any {
	m := map[string]any{}
	for i, n := 0, g.r.Intn(5); i < n; i++ {
		m[g.key()] = g.value(depth)
	}
	if depth == 0 && g.r.Intn(3) > 0 {
		m["items"] = g.items(0)
	}
	return m
}

// items is a keyed array, now and then one that is not: a duplicate id, an
// id that is not a string or number, an element that is not an object. At
// depth 0 an element sometimes has a keyed array "items" of its own.
func (g *propGen) items(depth int) []any {
	n := g.r.Intn(5)
	out := make([]any, 0, n+1)
	strIDs := g.r.Intn(3) == 0
	for i := 0; i < n; i++ {
		var id any = json.Number(fmt.Sprint(i))
		if strIDs {
			id = fmt.Sprint("s", i)
		}
		e := map[string]any{"id": id, "v": g.scalar()}
		if depth == 0 && g.r.Intn(3) == 0 {
			e["items"] = g.items(depth + 1)
		}
		out = append(out, e)
	}
	g.r.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	if n > 0 && g.r.Intn(10) == 0 {
		switch g.r.Intn(3) {
		case 0:
			out = append(out, map[string]any{"id": out[0].(map[string]any)["id"], "v": json.Number("1")})
		case 1:
			out[g.r.Intn(n)].(map[string]any)["id"] = []any{true, nil, map[string]any{}}[g.r.Intn(3)]
		case 2:
			out = append(out, json.Number("7"))
		}
	}
	return out
}

func clone(v any) any {
	b, _ := json.Marshal(v)
	out, _ := decodeAny(b)
	return out
}

// mutate makes 0-3 random edits somewhere in the object tree of v.
func (g *propGen) mutate(v map[string]any) {
	for i, n := 0, g.r.Intn(4); i < n; i++ {
		obj := v
		// Walk down into a random nested object or keyed element.
		for step := 0; step < 3 && g.r.Intn(2) == 0; step++ {
			var subs []map[string]any
			keys := make([]string, 0, len(obj))
			for k := range obj {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				switch x := obj[k].(type) {
				case map[string]any:
					subs = append(subs, x)
				case []any:
					if k == "items" {
						for _, e := range x {
							if m, ok := e.(map[string]any); ok {
								subs = append(subs, m)
							}
						}
					}
				}
			}
			if len(subs) == 0 {
				break
			}
			obj = subs[g.r.Intn(len(subs))]
		}
		it, hasItems := obj["items"].([]any)
		switch op := g.r.Intn(8); {
		case op == 0:
			delete(obj, g.key())
		case op == 1 && hasItems && len(it) > 0: // remove an element
			j := g.r.Intn(len(it))
			obj["items"] = append(it[:j:j], it[j+1:]...)
		case op == 2 && hasItems: // add an element
			// New ids come from a small pool so both sides sometimes add the same one.
			id := json.Number(fmt.Sprint(10 + g.r.Intn(3)))
			dup := false
			for _, e := range it {
				eid, _ := elemID(e)
				dup = dup || eid == "n"+string(id)
			}
			if !dup {
				j := g.r.Intn(len(it) + 1)
				obj["items"] = append(it[:j:j], append([]any{map[string]any{"id": id, "v": g.scalar()}}, it[j:]...)...)
			}
		case (op == 3 || op == 4) && hasItems && len(it) > 1: // move an element
			j, k := g.r.Intn(len(it)), g.r.Intn(len(it)-1)
			e := it[j]
			rest := append(it[:j:j], it[j+1:]...)
			obj["items"] = append(rest[:k:k], append([]any{e}, rest[k:]...)...)
		case op == 5 && hasItems && len(it) > 0: // change an element's v
			if m, ok := it[g.r.Intn(len(it))].(map[string]any); ok {
				m["v"] = g.scalar()
			}
		default:
			obj[g.key()] = g.value(1)
		}
	}
}

// propStyle is how a side is written.
type propStyle struct {
	indent, nl string // indent "" is compact
	html       bool   // escape <, >, & in strings
}

func (s propStyle) write(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(s.html)
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return s.format(bytes.TrimRight(buf.Bytes(), "\n"))
}

// format re-lays out the JSON text b in this style.
func (s propStyle) format(b []byte) []byte {
	var c bytes.Buffer
	if err := json.Compact(&c, b); err != nil {
		panic(err)
	}
	b = c.Bytes()
	if s.indent != "" {
		var ib bytes.Buffer
		_ = json.Indent(&ib, b, "", s.indent)
		b = bytes.ReplaceAll(ib.Bytes(), []byte("\n"), []byte(s.nl))
	}
	return append(b, s.nl...)
}

// litKey is key k as a string literal written in style s.
func (s propStyle) litKey(k string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(s.html)
	_ = enc.Encode(k)
	return strings.TrimRight(buf.String(), "\n")
}

func (g *propGen) style() propStyle {
	return propStyle{
		indent: []string{"  ", "    ", "\t"}[g.r.Intn(3)],
		nl:     []string{"\n", "\r\n"}[g.r.Intn(2)],
		html:   g.r.Intn(2) == 0,
	}
}

// roughen adds odd but valid whitespace outside strings: spaces after colons
// and before commas, blank lines after commas, a space after an opening
// bracket.
func (g *propGen) roughen(b []byte, nl string) []byte {
	var out []byte
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c == ',' && g.r.Intn(5) == 0 {
			out = append(out, "  "...)
		}
		out = append(out, c)
		switch {
		case c == '"':
			for i++; b[i] != '"'; i++ {
				if b[i] == '\\' {
					out = append(out, b[i])
					i++
				}
				out = append(out, b[i])
			}
			out = append(out, '"')
		case c == ':' && g.r.Intn(3) == 0:
			out = append(out, strings.Repeat(" ", 1+g.r.Intn(3))...)
		case c == ',' && g.r.Intn(4) == 0:
			out = append(out, nl...)
		case (c == '{' || c == '[') && g.r.Intn(4) == 0:
			out = append(out, ' ')
		}
	}
	return out
}

// leadCommas moves every comma that ends a line to the start of the next
// one, after its indentation: `1,\n  "b"` becomes `1\n  , "b"`.
func leadCommas(b []byte, nl string) []byte {
	var out []byte
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case c == '"':
			j := i + 1
			for ; b[j] != '"'; j++ {
				if b[j] == '\\' {
					j++
				}
			}
			out = append(out, b[i:j+1]...)
			i = j
		case c == ',' && bytes.HasPrefix(b[i+1:], []byte(nl)):
			j := i + 1 + len(nl)
			for j < len(b) && (b[j] == ' ' || b[j] == '\t') {
				j++
			}
			out = append(out, nl...)
			out = append(out, b[i+1+len(nl):j]...)
			out = append(out, ", "...)
			i = j - 1
		default:
			out = append(out, c)
		}
	}
	return out
}

// wantOrder is the exact element order of a merged keyed array, worked out
// apart from mergeOrder: start from the leading side's ids; walk the other
// side's, and put each id the leading side lacks right after the last id
// the walk passed (or first); then drop the ids not kept.
func wantOrder(lead, other []string, kept map[string]bool) []string {
	res := slices.Clone(lead)
	at := -1
	for _, id := range other {
		if i := slices.Index(res, id); i >= 0 {
			at = i
			continue
		}
		at++
		res = slices.Insert(res, at, id)
	}
	return slices.DeleteFunc(res, func(id string) bool { return !kept[id] })
}

// checkOrder walks the merged value o alongside base, target and draft (all
// normalised) and checks the exact element order of every keyed array the
// four have at the same place: the leading side's order (target's, or the
// draft's when only the draft moved elements, see json.go) with the other
// side's new elements after their neighbour; an element both added stays at
// the leading side's place.
func checkOrder(o, b, t, d any) error {
	switch ox := o.(type) {
	case map[string]any:
		bm, ok1 := b.(map[string]any)
		tm, ok2 := t.(map[string]any)
		dm, ok3 := d.(map[string]any)
		if !ok1 || !ok2 || !ok3 {
			return nil
		}
		for k, v := range ox {
			bv, ok1 := bm[k]
			tv, ok2 := tm[k]
			dv, ok3 := dm[k]
			if ok1 && ok2 && ok3 {
				if err := checkOrder(v, bv, tv, dv); err != nil {
					return fmt.Errorf("%s%w", jsonKeyPath(k), err)
				}
			}
		}
	case keyedList:
		bk, ok1 := b.(keyedList)
		tk, ok2 := t.(keyedList)
		dk, ok3 := d.(keyedList)
		if !ok1 || !ok2 || !ok3 {
			return nil
		}
		lead, other := tk.ids, dk.ids
		if !sameRel(bk.ids, dk.ids) && sameRel(bk.ids, tk.ids) {
			lead, other = dk.ids, tk.ids
		}
		kept := map[string]bool{}
		for _, id := range ox.ids {
			kept[id] = true
		}
		if want := wantOrder(lead, other, kept); !slices.Equal(ox.ids, want) {
			return fmt.Errorf(": element order %v, want %v (base %v, target %v, draft %v)", ox.ids, want, bk.ids, tk.ids, dk.ids)
		}
		for _, id := range ox.ids {
			be, ok1 := bk.elem[id]
			te, ok2 := tk.elem[id]
			de, ok3 := dk.elem[id]
			if ok1 && ok2 && ok3 {
				if err := checkOrder(ox.elem[id], be, te, de); err != nil {
					return fmt.Errorf("[%s]%w", id, err)
				}
			}
		}
	}
	return nil
}

// checkKept walks out alongside target, base and draft: a value the draft
// left as in base must be target's text byte for byte; a scalar only the
// draft changed must be the draft's text byte for byte.
func checkKept(out, tg, b, d []byte, field string) error {
	eq := func(x, y []byte) bool {
		vx, _ := decodeAny(x)
		vy, _ := decodeAny(y)
		return reflect.DeepEqual(norm(vx, field), norm(vy, field))
	}
	switch {
	case eq(d, b):
		if !bytes.Equal(out, tg) {
			return fmt.Errorf("value untouched by the draft rewritten: %q, target has %q", out, tg)
		}
		return nil
	case eq(tg, b) && d[0] != '{' && d[0] != '[':
		if !bytes.Equal(out, d) {
			return fmt.Errorf("draft's scalar rewritten: %q, draft has %q", out, d)
		}
		return nil
	}
	if out[0] == '{' && tg[0] == '{' && b[0] == '{' && d[0] == '{' {
		var mo, mt, mb, md map[string]json.RawMessage
		for _, x := range []struct {
			src []byte
			dst *map[string]json.RawMessage
		}{{out, &mo}, {tg, &mt}, {b, &mb}, {d, &md}} {
			if err := json.Unmarshal(x.src, x.dst); err != nil {
				return err
			}
		}
		for k, vo := range mo {
			vt, ok1 := mt[k]
			vb, ok2 := mb[k]
			vd, ok3 := md[k]
			if ok1 && ok2 && ok3 {
				if err := checkKept(vo, vt, vb, vd, k); err != nil {
					return fmt.Errorf("%s: %w", jsonKeyPath(k), err)
				}
			}
		}
		return nil
	}
	if field != "items" || out[0] != '[' || tg[0] != '[' || b[0] != '[' || d[0] != '[' {
		return nil
	}
	byID := func(src []byte) map[string]json.RawMessage {
		v, _ := decodeAny(src)
		if _, ok := norm(v, "items").(keyedList); !ok {
			return nil
		}
		var raws []json.RawMessage
		_ = json.Unmarshal(src, &raws)
		m := map[string]json.RawMessage{}
		for _, r := range raws {
			e, _ := decodeAny(r)
			id, _ := elemID(e)
			m[id] = r
		}
		return m
	}
	mo, mt, mb, md := byID(out), byID(tg), byID(b), byID(d)
	if mo == nil || mt == nil || mb == nil || md == nil {
		return nil
	}
	for id, vo := range mo {
		vt, ok1 := mt[id]
		vb, ok2 := mb[id]
		vd, ok3 := md[id]
		if ok1 && ok2 && ok3 {
			if err := checkKept(vo, vt, vb, vd, ""); err != nil {
				return fmt.Errorf("[%s]: %w", id, err)
			}
		}
	}
	return nil
}

// scalarEdits is how many scalar values the draft d changed from base b
// (normalised), or -1 when it changed anything else: added or removed a key
// or element, moved an element, changed an unkeyed array or a value's kind.
func scalarEdits(b, d any) int {
	switch x := b.(type) {
	case map[string]any:
		y, ok := d.(map[string]any)
		if !ok || len(x) != len(y) {
			return -1
		}
		n := 0
		for k, v := range x {
			w, ok := y[k]
			if !ok {
				return -1
			}
			c := scalarEdits(v, w)
			if c < 0 {
				return -1
			}
			n += c
		}
		return n
	case keyedList:
		y, ok := d.(keyedList)
		if !ok || !reflect.DeepEqual(x.ids, y.ids) {
			return -1
		}
		n := 0
		for _, id := range x.ids {
			c := scalarEdits(x.elem[id], y.elem[id])
			if c < 0 {
				return -1
			}
			n += c
		}
		return n
	case []any:
		if !reflect.DeepEqual(b, d) {
			return -1
		}
		return 0
	}
	switch d.(type) {
	case map[string]any, keyedList, []any:
		return -1
	}
	if reflect.DeepEqual(b, d) {
		return 0
	}
	return 1
}

var elemIDRe = regexp.MustCompile(`"id":\s*(\S+?)\s*[,}]`)

// checkHunkSide checks one side of a conflict hunk against that side's
// document, independently of how the merge found the lines: the range is the
// lines the conflicting member is on, starting at its key (or, for an
// element, its opening brace); an absent member is an empty range before a
// closing bracket. layout is set when the side is laid out one member per
// line, so the range's text must be exactly the member.
func checkHunkSide(doc []byte, st propStyle, layout bool, path string, r core.LineRange, text string, truncated bool) error {
	lines := strings.SplitAfter(string(doc), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if r.From < 1 || r.To > len(lines) || r.To < r.From-1 {
		return fmt.Errorf("range %+v out of %d lines", r, len(lines))
	}
	if r.To == r.From-1 { // absent here
		if text != "" || !strings.ContainsAny(lines[r.From-1], "}]") {
			return fmt.Errorf("empty range %+v not before a closing bracket: %q", r, lines[r.From-1])
		}
		return nil
	}
	got := strings.Join(lines[r.From-1:r.To], "")
	if !truncated && text != got {
		return fmt.Errorf("hunk text %q, lines %+v are %q", text, r, got)
	}
	if path == "$" {
		if r.From != 1 || r.To != len(lines) {
			return fmt.Errorf("whole document at %+v of %d lines", r, len(lines))
		}
		return nil
	}
	var member string // the member's text from its start to the end of line To
	var elemRaw string
	if strings.HasSuffix(path, "]") && strings.HasPrefix(path[strings.LastIndex(path, "["):], "[id=") {
		elemRaw = path[strings.LastIndex(path, "[")+4 : len(path)-1]
		found := false
		for _, m := range elemIDRe.FindAllStringSubmatch(got, -1) {
			found = found || m[1] == elemRaw
		}
		if !found {
			return fmt.Errorf("element %s not at lines %+v: %q", elemRaw, r, got)
		}
		i := strings.IndexByte(got, '{')
		if layout && strings.TrimSpace(got[:i]) != "" {
			return fmt.Errorf("element %s does not start line %d: %q", elemRaw, r.From, got)
		}
		member = "[" + got[i:]
	} else {
		var key string
		if strings.HasSuffix(path, "]") {
			if err := json.Unmarshal([]byte(path[strings.LastIndex(path, "[")+1:len(path)-1]), &key); err != nil {
				return err
			}
		} else {
			key = path[strings.LastIndex(path, ".")+1:]
		}
		lit := st.litKey(key) + ":"
		i := strings.Index(lines[r.From-1], lit)
		if i < 0 {
			return fmt.Errorf("key %s not on line %d: %q", lit, r.From, lines[r.From-1])
		}
		member = "{" + got[i:]
	}
	if layout {
		// The member is all of the range: what follows it on line To is
		// at most a comma.
		member = strings.TrimRight(member, " \t\r\n,")
		closeCh := "}"
		if member[0] == '[' {
			closeCh = "]"
		}
		v, err := decodeAny([]byte(member + closeCh))
		if err != nil {
			return fmt.Errorf("lines %+v are not exactly the member: %q", r, got)
		}
		if elemRaw != "" {
			want, _ := decodeAny([]byte(`{"id":` + elemRaw + `}`))
			wid, _ := elemID(want)
			if l := v.([]any); len(l) != 1 {
				return fmt.Errorf("lines %+v are %d elements: %q", r, len(l), got)
			} else if id, _ := elemID(l[0]); id != wid {
				return fmt.Errorf("lines %+v are element %s, want %s", r, id, wid)
			}
		}
	}
	return nil
}

func TestMergeJSONProperties(t *testing.T) {
	g := &propGen{r: rand.New(rand.NewSource(179))}
	base2 := propStyle{indent: "  ", nl: "\n", html: true}
	var clean, conflicted, merged, keyedMerged, draftMoved, orderConflicts, rough, leading, verbatimDraft, notKeyed, scalarOnly, nestedKeyed int
	for i := 0; i < 6000; i++ {
		bv := g.object(0)
		tv, dv := clone(bv).(map[string]any), clone(bv).(map[string]any)
		g.mutate(tv)
		g.mutate(dv)

		tst := g.style()
		var dst propStyle
		switch g.r.Intn(3) {
		case 0:
			dst = tst
			dst.html = g.r.Intn(2) == 0 // literals may differ, the layout not
		case 1:
			dst = propStyle{nl: "\n", html: g.r.Intn(2) == 0} // compact
		default:
			dst = g.style()
		}
		base, target, draft := base2.write(bv), tst.write(tv), dst.write(dv)
		isRough := g.r.Intn(4) == 0
		if isRough {
			rough++
			if g.r.Intn(2) == 0 {
				leading++
				target = leadCommas(target, tst.nl)
			} else {
				target = g.roughen(target, tst.nl)
			}
		}

		nb, nt, nd := decodeNorm(t, base, ""), decodeNorm(t, target, ""), decodeNorm(t, draft, "")
		want, wantConflict := refMerge(nb, nt, nd)
		if _, ok := nb.(map[string]any)["items"].([]any); ok {
			notKeyed++
		}

		out, ok, hunks, err := Merger{}.Merge3With(core.StrategyJSON, propOpts, base, target, draft)
		if err != nil {
			t.Fatal(err)
		}
		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("case %d: %s\nbase   %q\ntarget %q\ndraft  %q\nout    %q\nhunks  %+v",
				i, fmt.Sprintf(format, args...), base, target, draft, out, hunks)
		}
		if ok == wantConflict {
			fail("ok=%v, reference conflict=%v", ok, wantConflict)
		}
		// The outcome is the json merge's own: its last check on the
		// output (writtenAs) never had to fall back to the text merge.
		if _, _, _, _, done := mergeJSON(propOpts, base, target, draft); !done {
			fail("json merge fell back to the text merge")
		}

		// Element order of $.items: the side that moved elements leads.
		bi, bk := nb.(map[string]any)["items"].(keyedList)
		ti, tk := nt.(map[string]any)["items"].(keyedList)
		di, dk := nd.(map[string]any)["items"].(keyedList)
		keyed := bk && tk && dk
		tMoved := keyed && !sameRel(bi.ids, ti.ids)
		dMoved := keyed && !sameRel(bi.ids, di.ids)

		if !ok {
			// Conflicts are reported, never silently resolved.
			conflicted++
			if len(hunks) == 0 || out != nil {
				fail("conflict without hunks or with output")
			}
			_, _, jh, cs, done := mergeJSON(propOpts, base, target, draft)
			if !done || !reflect.DeepEqual(jh, hunks) || len(cs) != len(hunks) {
				fail("mergeJSON disagrees: done=%v %+v", done, jh)
			}
			for k, h := range hunks {
				p := cs[k].path
				if p == "$.items" && tMoved && dMoved {
					orderConflicts++
				}
				for _, side := range []struct {
					name   string
					doc    []byte
					st     propStyle
					layout bool
					r      core.LineRange
					text   string
				}{
					{"base", base, base2, true, h.BaseLines, h.Base},
					{"target", target, tst, !isRough, h.TargetLines, h.Target},
					{"draft", draft, dst, dst.indent != "", h.DraftLines, h.Draft},
				} {
					if err := checkHunkSide(side.doc, side.st, side.layout, p, side.r, side.text, h.Truncated); err != nil {
						fail("hunk %d (%s), %s: %v", k, p, side.name, err)
					}
				}
			}
		} else {
			// No change from either side is lost.
			clean++
			if !reflect.DeepEqual(nb, nt) && !reflect.DeepEqual(nb, nd) && !reflect.DeepEqual(nt, nd) {
				merged++ // a real three-way merge, not a trivial pick
				items := func(v any) any { return v.(map[string]any)["items"] }
				if !reflect.DeepEqual(items(nb), items(nt)) && !reflect.DeepEqual(items(nb), items(nd)) {
					keyedMerged++
				}
				if dMoved && !tMoved && !reflect.DeepEqual(items(nb), items(nt)) {
					draftMoved++
				}
			}
			got := decodeNorm(t, out, "")
			if !reflect.DeepEqual(toSet(got), toSet(want)) {
				fail("merged value differs from reference")
			}
			if err := checkOrder(got, nb, nt, nd); err != nil {
				fail("$%v", err)
			}
			if keyed {
				for _, id := range bi.ids {
					inner := func(k keyedList) any {
						if e, ok := k.elem[id].(map[string]any); ok {
							return e["items"]
						}
						return nil
					}
					if _, ok := inner(bi).(keyedList); ok && !reflect.DeepEqual(inner(bi), inner(ti)) && !reflect.DeepEqual(inner(bi), inner(di)) {
						nestedKeyed++ // a nested keyed array both sides changed
						break
					}
				}
			}
			// Unchanged regions keep their bytes (target identical to base
			// gives the draft as is, its relayout included).
			if bytes.Equal(target, base) {
				if !bytes.Equal(out, draft) {
					fail("target is base: want the draft")
				}
			} else if err := checkKept(bytes.TrimSpace(out), bytes.TrimSpace(target), bytes.TrimSpace(base), bytes.TrimSpace(draft), ""); err != nil {
				fail("%v", err)
			} else if n := scalarEdits(nb, nd); n >= 0 {
				// The draft only changed scalars: target's lines, at most n
				// of them changed (the layout of objects merged inside is
				// target's too, not only the values left alone).
				ol, tl := bytes.SplitAfter(out, []byte("\n")), bytes.SplitAfter(target, []byte("\n"))
				if len(ol) != len(tl) {
					fail("draft changed %d scalars: %d lines, target has %d", n, len(ol), len(tl))
				}
				diff := 0
				for k := range ol {
					if !bytes.Equal(ol[k], tl[k]) {
						diff++
					}
				}
				if diff > n {
					fail("draft changed %d scalars, %d lines differ from target", n, diff)
				}
				scalarOnly++
			}
			if dst == tst || (dst.indent == tst.indent && dst.nl == tst.nl) {
				verbatimDraft++
			}
			// A target laid out evenly: the output is laid out the same.
			if !isRough && len(tv) > 0 && !bytes.Equal(target, base) {
				if re := tst.format(out); !bytes.Equal(re, out) {
					fail("output not in target style, want %q", re)
				}
			}
		}
		// Swapping target and draft gives the same outcome and value.
		sout, sok, _, _ := Merger{}.Merge3With(core.StrategyJSON, propOpts, base, draft, target)
		if sok != ok || (ok && !reflect.DeepEqual(toSet(decodeNorm(t, sout, "")), toSet(decodeNorm(t, out, "")))) {
			fail("not symmetric: %v %q", sok, sout)
		}
	}
	t.Logf("%d clean (%d both sides changed, %d both changed items, %d both changed a nested items, %d kept a draft-only move, %d with the draft in target's layout, %d line-checked), %d conflicted (%d on element order); %d rough targets (%d leading commas), %d unkeyed items",
		clean, merged, keyedMerged, nestedKeyed, draftMoved, verbatimDraft, scalarOnly, conflicted, orderConflicts, rough, leading, notKeyed)
	if clean < 1000 || conflicted < 500 || merged < 500 || keyedMerged < 100 || nestedKeyed < 20 || draftMoved < 50 || orderConflicts < 10 || verbatimDraft < 300 || notKeyed < 50 || scalarOnly < 300 || leading < 300 {
		t.Fatal("generator too one-sided")
	}
}
