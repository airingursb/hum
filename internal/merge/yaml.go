package merge

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A small reader for the YAML subset .hum/merge.yaml needs, so the module
// stays on the standard library. It reads one document of block mappings,
// block sequences (also "key:" followed by "- item" at the same indent),
// flow sequences and flow mappings on one line, plain, single-quoted and
// double-quoted scalars, and "#" comments. Anything else (anchors, aliases,
// tags, block scalars | and >, multi-line flow or plain scalars, several
// documents, tabs in indentation) is a syntax error rather than a guess, so a
// file this reader accepts reads the same in any YAML 1.2 parser.

type ykind int

const (
	yNull ykind = iota
	yScalar
	ySeq
	yMap
)

type ynode struct {
	kind   ykind
	line   int
	value  string // yScalar
	quoted bool   // yScalar written with quotes: always a string
	items  []*ynode
	keys   []string
	klines []int // line of each key
	vals   []*ynode
}

func (n *ynode) get(key string) (*ynode, int, bool) {
	for i, k := range n.keys {
		if k == key {
			return n.vals[i], n.klines[i], true
		}
	}
	return nil, 0, false
}

type yamlError struct {
	line int
	msg  string
}

func (e *yamlError) Error() string { return fmt.Sprintf("line %d: %s", e.line, e.msg) }

type yline struct {
	n      int // 1-based line number
	indent int
	text   string
}

type yparser struct {
	lines []yline
	pos   int
}

func parseYAML(data []byte) (*ynode, error) {
	if !utf8.Valid(data) {
		return nil, &yamlError{1, "file is not valid UTF-8"}
	}
	src := strings.TrimPrefix(string(data), "\ufeff")
	p := &yparser{}
	started := false
	for i, raw := range strings.Split(src, "\n") {
		n := i + 1
		raw = strings.TrimSuffix(raw, "\r")
		body := strings.TrimLeft(raw, " ")
		indent := len(raw) - len(body)
		text, err := stripComment(body, n)
		if err != nil {
			return nil, err
		}
		text = strings.TrimRight(text, " \t")
		if strings.TrimLeft(text, " \t") == "" {
			continue
		}
		if strings.HasPrefix(text, "\t") {
			return nil, &yamlError{n, "tabs are not allowed in indentation"}
		}
		if indent == 0 && (text == "---" || strings.HasPrefix(text, "--- ")) {
			if started || text != "---" {
				return nil, &yamlError{n, "only one document without content on the --- line is supported"}
			}
			started = true
			continue
		}
		if indent == 0 && (text == "..." || strings.HasPrefix(text, "%")) {
			return nil, &yamlError{n, "document end markers and directives are not supported"}
		}
		started = true
		p.lines = append(p.lines, yline{n: n, indent: indent, text: text})
	}
	if len(p.lines) == 0 {
		return &ynode{kind: yNull, line: 1}, nil
	}
	root, err := p.node(0)
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.lines) {
		return nil, &yamlError{p.lines[p.pos].n, "unexpected indentation"}
	}
	return root, nil
}

// stripComment cuts a "#" comment that is not inside a quoted scalar. A quote
// opens a quoted scalar only where a scalar can start.
func stripComment(s string, line int) (string, error) {
	inS, inD := false, false
	prev := byte(0) // last non-space byte outside quotes
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inD:
			if c == '\\' {
				i++
			} else if c == '"' {
				inD = false
				prev = c
			}
		case inS:
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
				} else {
					inS = false
					prev = c
				}
			}
		case c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t'):
			return s[:i], nil
		case (c == '"' || c == '\'') && strings.IndexByte("\x00:-[{,?", prev) >= 0:
			if c == '"' {
				inD = true
			} else {
				inS = true
			}
		case c != ' ' && c != '\t':
			prev = c
		}
	}
	if inS || inD {
		return "", &yamlError{line, "unterminated quoted string (multi-line strings are not supported)"}
	}
	return s, nil
}

func isSeqItem(text string) bool { return text == "-" || strings.HasPrefix(text, "- ") }

// node parses the block node starting at the current line, whose indent must
// be at least min. Nothing there means null.
func (p *yparser) node(min int) (*ynode, error) {
	if p.pos >= len(p.lines) || p.lines[p.pos].indent < min {
		line := 0
		if p.pos > 0 {
			line = p.lines[p.pos-1].n
		}
		return &ynode{kind: yNull, line: line}, nil
	}
	l := p.lines[p.pos]
	if isSeqItem(l.text) {
		return p.seq(l.indent)
	}
	if _, _, ok, err := splitKey(l.text, l.n); err != nil {
		return nil, err
	} else if ok {
		return p.mapping(l.indent)
	}
	p.pos++
	n, err := parseInline(l.text, l.n)
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.lines) && p.lines[p.pos].indent > l.indent {
		return nil, &yamlError{p.lines[p.pos].n, "multi-line values are not supported"}
	}
	return n, nil
}

func (p *yparser) seq(ind int) (*ynode, error) {
	out := &ynode{kind: ySeq, line: p.lines[p.pos].n}
	for p.pos < len(p.lines) {
		l := p.lines[p.pos]
		if l.indent < ind {
			break
		}
		if l.indent > ind {
			return nil, &yamlError{l.n, "unexpected indentation"}
		}
		if !isSeqItem(l.text) {
			break
		}
		rest := strings.TrimLeft(l.text[1:], " ")
		var item *ynode
		var err error
		if rest == "" {
			p.pos++
			item, err = p.node(ind + 1)
			if item != nil && item.kind == yNull {
				item.line = l.n
			}
		} else {
			// Parse the rest of the line as a node at its own column.
			col := ind + len(l.text) - len(rest)
			p.lines[p.pos] = yline{n: l.n, indent: col, text: rest}
			item, err = p.node(col)
		}
		if err != nil {
			return nil, err
		}
		out.items = append(out.items, item)
	}
	return out, nil
}

func (p *yparser) mapping(ind int) (*ynode, error) {
	out := &ynode{kind: yMap, line: p.lines[p.pos].n}
	for p.pos < len(p.lines) {
		l := p.lines[p.pos]
		if l.indent < ind {
			break
		}
		if l.indent > ind {
			return nil, &yamlError{l.n, "unexpected indentation"}
		}
		if isSeqItem(l.text) {
			return nil, &yamlError{l.n, "a list item where a key was expected"}
		}
		key, rest, ok, err := splitKey(l.text, l.n)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, &yamlError{l.n, "expected key: value"}
		}
		if _, _, dup := out.get(key); dup {
			return nil, &yamlError{l.n, fmt.Sprintf("duplicate key %q", key)}
		}
		p.pos++
		var val *ynode
		switch {
		case rest != "":
			val, err = parseInline(rest, l.n)
			if err == nil && p.pos < len(p.lines) && p.lines[p.pos].indent > ind {
				err = &yamlError{p.lines[p.pos].n, "unexpected indentation (multi-line values are not supported)"}
			}
		case p.pos < len(p.lines) && p.lines[p.pos].indent > ind:
			val, err = p.node(ind + 1)
		case p.pos < len(p.lines) && p.lines[p.pos].indent == ind && isSeqItem(p.lines[p.pos].text):
			val, err = p.seq(ind)
		default:
			val = &ynode{kind: yNull, line: l.n}
		}
		if err != nil {
			return nil, err
		}
		out.keys = append(out.keys, key)
		out.klines = append(out.klines, l.n)
		out.vals = append(out.vals, val)
	}
	return out, nil
}

// splitKey splits "key: rest" (or "key:"). ok=false means the text is not a
// mapping entry.
func splitKey(text string, line int) (key, rest string, ok bool, err error) {
	if text == "" || strings.IndexByte("[{", text[0]) >= 0 {
		return "", "", false, nil
	}
	if text[0] == '"' || text[0] == '\'' {
		v, n, err := parseQuoted(text, line)
		if err != nil {
			return "", "", false, err
		}
		after := strings.TrimLeft(text[n:], " ")
		if after == ":" || strings.HasPrefix(after, ": ") {
			return v, strings.TrimLeft(after[1:], " "), true, nil
		}
		return "", "", false, nil
	}
	for i := 0; i < len(text); i++ {
		if text[i] == ':' && (i+1 == len(text) || text[i+1] == ' ') {
			k := strings.TrimRight(text[:i], " ")
			if k == "" {
				return "", "", false, &yamlError{line, "empty key"}
			}
			if strings.IndexByte("&*!|>%@`?", k[0]) >= 0 {
				return "", "", false, &yamlError{line, fmt.Sprintf("unsupported key %q", k)}
			}
			return k, strings.TrimLeft(text[i+1:], " "), true, nil
		}
	}
	return "", "", false, nil
}

// parseInline parses a value written on one line.
func parseInline(s string, line int) (*ynode, error) {
	if s[0] == '[' || s[0] == '{' {
		i := 0
		n, err := parseFlow(s, &i, line)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(s[i:]) != "" {
			return nil, &yamlError{line, "unexpected text after a flow collection"}
		}
		return n, nil
	}
	if s[0] == '"' || s[0] == '\'' {
		v, n, err := parseQuoted(s, line)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(s[n:]) != "" {
			return nil, &yamlError{line, "unexpected text after a quoted string"}
		}
		return &ynode{kind: yScalar, line: line, value: v, quoted: true}, nil
	}
	if err := checkPlainStart(s, line); err != nil {
		return nil, err
	}
	if strings.Contains(s, ": ") || strings.HasSuffix(s, ":") {
		return nil, &yamlError{line, "nested mappings must go on their own lines"}
	}
	return plainNode(s, line), nil
}

func plainNode(s string, line int) *ynode {
	switch s {
	case "~", "null", "Null", "NULL":
		return &ynode{kind: yNull, line: line}
	}
	return &ynode{kind: yScalar, line: line, value: s}
}

func checkPlainStart(s string, line int) error {
	switch s[0] {
	case '*', '&':
		return &yamlError{line, fmt.Sprintf("anchors and aliases are not supported (quote %q if it is a pattern)", s)}
	case '!':
		return &yamlError{line, "tags are not supported"}
	case '|', '>':
		return &yamlError{line, "block scalars are not supported"}
	case '%', '@', '`':
		return &yamlError{line, fmt.Sprintf("a plain value cannot start with %q; quote it", s[0])}
	case '-', '?', ':':
		if len(s) == 1 || s[1] == ' ' {
			return &yamlError{line, fmt.Sprintf("unexpected %q", s[0])}
		}
	}
	return nil
}

// parseFlow parses [..] or {..} starting at s[*i].
func parseFlow(s string, i *int, line int) (*ynode, error) {
	skip := func() {
		for *i < len(s) && s[*i] == ' ' {
			*i++
		}
	}
	open := s[*i]
	closeCh := byte(']')
	out := &ynode{kind: ySeq, line: line}
	if open == '{' {
		closeCh = '}'
		out.kind = yMap
	}
	*i++
	for {
		skip()
		if *i >= len(s) {
			return nil, &yamlError{line, fmt.Sprintf("missing %q (flow collections must fit on one line)", closeCh)}
		}
		if s[*i] == closeCh {
			*i++
			return out, nil
		}
		if open == '{' {
			k, err := parseFlowScalar(s, i, line, true)
			if err != nil {
				return nil, err
			}
			if k.kind != yScalar {
				return nil, &yamlError{line, "flow mapping keys must be scalars"}
			}
			skip()
			if *i >= len(s) || s[*i] != ':' {
				return nil, &yamlError{line, "expected : in flow mapping"}
			}
			*i++
			skip()
			v, err := parseFlowValue(s, i, line)
			if err != nil {
				return nil, err
			}
			if _, _, dup := out.get(k.value); dup {
				return nil, &yamlError{line, fmt.Sprintf("duplicate key %q", k.value)}
			}
			out.keys = append(out.keys, k.value)
			out.klines = append(out.klines, line)
			out.vals = append(out.vals, v)
		} else {
			v, err := parseFlowValue(s, i, line)
			if err != nil {
				return nil, err
			}
			out.items = append(out.items, v)
		}
		skip()
		if *i < len(s) && s[*i] == ',' {
			*i++
			continue
		}
		if *i < len(s) && s[*i] == closeCh {
			continue
		}
		return nil, &yamlError{line, fmt.Sprintf("expected , or %q", closeCh)}
	}
}

func parseFlowValue(s string, i *int, line int) (*ynode, error) {
	if *i < len(s) && (s[*i] == '[' || s[*i] == '{') {
		return parseFlow(s, i, line)
	}
	return parseFlowScalar(s, i, line, false)
}

// parseFlowScalar reads a quoted or plain scalar inside a flow collection.
// A plain one ends at , ] } or, as a key, at ": ".
func parseFlowScalar(s string, i *int, line int, isKey bool) (*ynode, error) {
	if *i < len(s) && (s[*i] == '"' || s[*i] == '\'') {
		v, n, err := parseQuoted(s[*i:], line)
		if err != nil {
			return nil, err
		}
		*i += n
		return &ynode{kind: yScalar, line: line, value: v, quoted: true}, nil
	}
	start := *i
	for *i < len(s) {
		c := s[*i]
		if c == ',' || c == ']' || c == '}' || c == '[' || c == '{' {
			break
		}
		if c == ':' && (*i+1 == len(s) || s[*i+1] == ' ' || s[*i+1] == ',' || s[*i+1] == ']' || s[*i+1] == '}') {
			if isKey {
				break
			}
			return nil, &yamlError{line, "unexpected : in a flow value; quote it"}
		}
		*i++
	}
	v := strings.TrimRight(s[start:*i], " ")
	if v == "" {
		return nil, &yamlError{line, "empty entry in a flow collection"}
	}
	if err := checkPlainStart(v, line); err != nil {
		return nil, err
	}
	return plainNode(v, line), nil
}

// parseQuoted reads a quoted scalar at the start of s and returns its value
// and the number of bytes it used.
func parseQuoted(s string, line int) (string, int, error) {
	q := s[0]
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		if q == '\'' {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				return b.String(), i + 1, nil
			}
			b.WriteByte(c)
			continue
		}
		switch c {
		case '"':
			return b.String(), i + 1, nil
		case '\\':
			if i+1 >= len(s) {
				return "", 0, &yamlError{line, "unterminated escape"}
			}
			i++
			switch e := s[i]; e {
			case '\\', '"', '/':
				b.WriteByte(e)
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case '0':
				b.WriteByte(0)
			case ' ':
				b.WriteByte(' ')
			case 'x', 'u', 'U':
				width := map[byte]int{'x': 2, 'u': 4, 'U': 8}[e]
				if i+width >= len(s) {
					return "", 0, &yamlError{line, "short \\" + string(e) + " escape"}
				}
				v, err := strconv.ParseUint(s[i+1:i+1+width], 16, 32)
				if err != nil || !utf8.ValidRune(rune(v)) {
					return "", 0, &yamlError{line, "bad \\" + string(e) + " escape"}
				}
				b.WriteRune(rune(v))
				i += width
			default:
				return "", 0, &yamlError{line, fmt.Sprintf("unsupported escape \\%c", e)}
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", 0, &yamlError{line, "unterminated quoted string"}
}
