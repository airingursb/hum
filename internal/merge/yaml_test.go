package merge

import "testing"

func TestYAMLScalars(t *testing.T) {
	cases := []struct {
		in, want string
		quoted   bool
	}{
		{`k: plain value`, "plain value", false},
		{`k: "dq \"x\" \\ \t \u00e9 \x41"`, "dq \"x\" \\ \t é A", true},
		{`k: 'it''s'`, "it's", true},
		{`k: don't # comment`, "don't", false},
		{`k: http://example.invalid/x`, "http://example.invalid/x", false},
		{`k: a#b`, "a#b", false},
		{`k: "a # not a comment"   # a comment`, "a # not a comment", true},
		{`k: 中文 # 注释`, "中文", false},
		{`"quoted key": v`, "v", false},
	}
	for _, c := range cases {
		root, err := parseYAML([]byte(c.in + "\n"))
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if root.kind != yMap || len(root.vals) != 1 {
			t.Errorf("%q: not a one-key mapping", c.in)
			continue
		}
		v := root.vals[0]
		if v.kind != yScalar || v.value != c.want || v.quoted != c.quoted {
			t.Errorf("%q: got %+v, want %q quoted=%v", c.in, v, c.want, c.quoted)
		}
	}
}

func TestYAMLStructure(t *testing.T) {
	in := `top:
  - a: 1
    b: [x, "y", [z]]
    c:
      d: e
  -
    a: 2
  - plain
  - - nested
    - list
other: {k: v, n: ~}
empty:
`
	root, err := parseYAML([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	top, _, _ := root.get("top")
	if top.kind != ySeq || len(top.items) != 4 {
		t.Fatalf("top = %+v", top)
	}
	first := top.items[0]
	b, _, _ := first.get("b")
	if b.kind != ySeq || len(b.items) != 3 || b.items[2].kind != ySeq || b.items[1].value != "y" {
		t.Fatalf("b = %+v", b)
	}
	c, _, _ := first.get("c")
	if d, _, _ := c.get("d"); d.value != "e" {
		t.Fatalf("c.d = %+v", d)
	}
	if a, line, _ := top.items[1].get("a"); a.value != "2" || line != 7 {
		t.Fatalf("second item a = %+v line %d", a, line)
	}
	if top.items[2].value != "plain" || top.items[3].kind != ySeq || len(top.items[3].items) != 2 {
		t.Fatalf("items 3,4 = %+v %+v", top.items[2], top.items[3])
	}
	other, _, _ := root.get("other")
	if n, _, _ := other.get("n"); n.kind != yNull {
		t.Fatalf("other.n = %+v", n)
	}
	if e, _, _ := root.get("empty"); e.kind != yNull {
		t.Fatalf("empty = %+v", e)
	}
}

func FuzzYAML(f *testing.F) {
	f.Add([]byte("a:\n  - b: [c, {d: e}]\n"))
	f.Add([]byte("- 'x''y'\n- \"\\u4e2d\"\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		root, err := parseYAML(data)
		if err == nil && root == nil {
			t.Fatal("nil root without error")
		}
		if err != nil {
			if _, ok := err.(*yamlError); !ok {
				t.Fatalf("error type %T", err)
			}
		}
	})
}
