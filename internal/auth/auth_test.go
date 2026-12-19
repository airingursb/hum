package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/airingursb/hum/internal/apierr"
)

func TestGenerateSecret(t *testing.T) {
	s, err := GenerateSecret(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidSecret(s) || len(s) != 47 || !strings.HasPrefix(s, "hum_") {
		t.Fatalf("bad secret %q", s)
	}
	// Deterministic with a fixed reader: 32 zero bytes.
	z, err := GenerateSecret(bytes.NewReader(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if want := "hum_" + strings.Repeat("A", 43); z != want {
		t.Fatalf("got %q want %q", z, want)
	}
	if _, err := GenerateSecret(bytes.NewReader(make([]byte, 5))); err == nil {
		t.Fatal("short reader: want error")
	}
}

func TestValidSecret(t *testing.T) {
	good := "hum_" + strings.Repeat("A", 43)
	tests := []struct {
		in   string
		want bool
	}{
		{good, true},
		{"hum_" + strings.Repeat("_", 42) + "w", true},  // last char low bits zero
		{"hum_" + strings.Repeat("A", 42), false},       // short
		{"hum_" + strings.Repeat("A", 44), false},       // long
		{"hum_" + strings.Repeat("A", 42) + "B", false}, // non-zero padding bits
		{"hum_" + strings.Repeat("A", 42) + "+", false}, // not url alphabet
		{"humk_" + strings.Repeat("A", 42), false},
		{"HUM_" + strings.Repeat("A", 43), false},
		{"", false},
	}
	for _, tt := range tests {
		if got := ValidSecret(tt.in); got != tt.want {
			t.Errorf("ValidSecret(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestSecretHash(t *testing.T) {
	s := "hum_" + strings.Repeat("A", 43)
	h := SecretHash(s)
	want := sha256.Sum256([]byte(s))
	if h != want {
		t.Fatalf("hash covers the full plaintext: got %s", hex.EncodeToString(h[:]))
	}
}

func TestParseBearer(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr error
	}{
		{"Bearer hum_x", "hum_x", nil},
		{"bearer hum_x", "hum_x", nil},
		{"BEARER   hum_x ", "hum_x", nil},
		{"", "", ErrNoCredentials},
		{"   ", "", ErrNoCredentials},
		{"Basic abc", "", ErrBadCredentials},
		{"Bearer", "", ErrBadCredentials},
		{"Bearer ", "", ErrBadCredentials},
		{"Bearer a b", "", ErrBadCredentials},
		{"hum_x", "", ErrBadCredentials},
	}
	for _, tt := range tests {
		got, err := ParseBearer(tt.in)
		if !errors.Is(err, tt.wantErr) || got != tt.want {
			t.Errorf("ParseBearer(%q) = %q, %v; want %q, %v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestULID(t *testing.T) {
	ts := time.UnixMilli(1734567890123)
	u, err := NewULID(ts, bytes.NewReader(make([]byte, 10)))
	if err != nil {
		t.Fatal(err)
	}
	// 1734567890123 ms = 0x193dc4d8ccb -> "01JFE4V36B", then 16 zero chars.
	if want := "01JFE4V36B" + strings.Repeat("0", 16); u != want {
		t.Fatalf("got %s want %s", u, want)
	}
	if !ValidULID(u) {
		t.Fatal("not valid")
	}
	k, err := NewKeyID(time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(k, "k_") || !ValidULID(k[2:]) {
		t.Fatalf("bad key id %q", k)
	}
	a, _ := NewULID(ts, nil)
	b, _ := NewULID(ts.Add(time.Millisecond), nil)
	if a[:10] >= b[:10] {
		t.Fatalf("time part not ordered: %s %s", a, b)
	}
	for _, bad := range []string{"", "8ZZZZZZZZZZZZZZZZZZZZZZZZZ", "01JFD1SSPB000000000000000I", "01JFD1SSPB00000000000000000"} {
		if ValidULID(bad) {
			t.Errorf("ValidULID(%q) = true", bad)
		}
	}
}

func TestCovers(t *testing.T) {
	tests := []struct {
		prefixes []string
		path     string
		want     bool
	}{
		{[]string{"/"}, "/hum/a.go", true},
		{[]string{"/"}, "/hum/", true},
		{[]string{"/hum/docs/"}, "/hum/docs/a.md", true},
		{[]string{"/hum/docs/"}, "/hum/docs/x/y.md", true},
		{[]string{"/hum/docs/"}, "/hum/docs/", true},
		{[]string{"/hum/docs/"}, "/hum/docs", false},
		{[]string{"/hum/docs/"}, "/hum/docsx/a.md", false},
		{[]string{"/hum/docs/"}, "/hum/", false},
		{[]string{"/hum/a.md"}, "/hum/a.md", true},
		{[]string{"/hum/a.md"}, "/hum/a.md/", false},
		{[]string{"/hum/a.md"}, "/hum/a.mdx", false},
		{[]string{"/hum/docs"}, "/hum/docs/a.md", false}, // no slash = single file
		{[]string{"/x/", "/hum/a.md"}, "/hum/a.md", true},
		{nil, "/hum/a.md", false},
		{[]string{""}, "/hum/a.md", false},
		{[]string{"/"}, "", false},
		// Non-canonical paths are never covered (review on #7).
		{[]string{"/hum/docs/"}, "/hum/docs/../secret/k.txt", false},
		{[]string{"/"}, "/hum/docs/../secret/k.txt", false},
		{[]string{"/hum/docs/"}, "/hum/docs/./a.md", false},
		{[]string{"/hum/docs/"}, "/hum/docs/..", false},
		{[]string{"/hum/docs/"}, "/hum/docs//a.md", false},
		{[]string{"/hum/docs/"}, "/hum/docs/a\\..\\b.md", false},
		{[]string{"/"}, "hum/a.md", false},
		{[]string{"/hum/docs/"}, "/hum/docs/\xff.md", false},
		{[]string{"/hum/docs/"}, "/hum/docs/e\u0301.md", false}, // NFD
		{[]string{"/hum/docs/"}, "/hum/docs/\u00e9.md", true},   // NFC
		// A non-canonical prefix covers nothing.
		{[]string{"/hum/../"}, "/hum/../a.md", false},
		{[]string{"/hum//"}, "/hum//a.md", false},
		{[]string{"/hum/docs/e\u0301/"}, "/hum/docs/e\u0301/a.md", false},
		{[]string{"/hum/../", "/hum/"}, "/hum/a.md", true},
	}
	for _, tt := range tests {
		if got := Covers(tt.prefixes, tt.path); got != tt.want {
			t.Errorf("Covers(%v, %q) = %v, want %v", tt.prefixes, tt.path, got, tt.want)
		}
	}
}

func TestCanonical(t *testing.T) {
	for _, ok := range []string{"/", "/hum/", "/hum/a.md", "/hum/docs/x/y.md", "/hum/.hum/merge.yaml", "/hum/a..b", "/hum/\u00e9/"} {
		if !Canonical(ok) {
			t.Errorf("Canonical(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "hum/a", "//", "/hum//a", "/hum/./a", "/hum/../a", "/hum/..", "/hum/.", "/hum/./", "/./", "/../", "/hum/a\\b", "/hum/e\u0301", "/hum/\xff"} {
		if Canonical(bad) {
			t.Errorf("Canonical(%q) = true", bad)
		}
	}
}

// coversRef is Covers as first written: canonical checks up front, then
// string comparison. Covers must answer the same.
func coversRef(prefixes []string, path string) bool {
	canon := func(p string) bool {
		if !strings.HasPrefix(p, "/") || !utf8.ValidString(p) || !norm.NFC.IsNormalString(p) {
			return false
		}
		if p == "/" {
			return true
		}
		if strings.ContainsRune(p, '\\') {
			return false
		}
		for _, seg := range strings.Split(strings.TrimSuffix(p[1:], "/"), "/") {
			if seg == "" || seg == "." || seg == ".." {
				return false
			}
		}
		return true
	}
	if !canon(path) {
		return false
	}
	for _, p := range prefixes {
		if canon(p) && coversOne(p, path) {
			return true
		}
	}
	return false
}

func TestCoversMatchesReference(t *testing.T) {
	parts := []string{"", "/", "//", "/hum", "/hum/", "/hum/docs", "/hum/docs/", "/hum/docs/a.md",
		"/hum/docs/../a.md", "/hum/./", "/hum/..", "/hum//a", "hum/a", "/hum/e\u0301/", "/hum/\u00e9/",
		"/hum/\u00e9/a", "/hum/e\u0301/a", "/hum/a\\b", "/hum/\xff/", "/hum/\xff/a", "/x/", "/hum/docsx/a"}
	for _, path := range parts {
		for _, a := range parts {
			for _, b := range parts {
				for _, ps := range [][]string{nil, {a}, {a, b}} {
					if got, want := Covers(ps, path), coversRef(ps, path); got != want {
						t.Errorf("Covers(%q, %q) = %v, reference %v", ps, path, got, want)
					}
				}
			}
		}
	}
}

func TestCoversDoesNotAllocate(t *testing.T) {
	prefixes := []string{"/hum/src/", "/hum/docs/", "/hum/README.md"}
	if n := testing.AllocsPerRun(100, func() {
		Covers(prefixes, "/hum/docs/design/15-events-and-adapters.md")
		Covers(prefixes, "/other/x.go")
	}); n != 0 {
		t.Fatalf("Covers allocates %v times per call", n)
	}
}

func BenchmarkCovers(b *testing.B) {
	prefixes := []string{"/hum/src/", "/hum/docs/", "/hum/README.md"}
	for i := 0; i < b.N; i++ {
		Covers(prefixes, "/hum/docs/design/15-events-and-adapters.md")
		Covers(prefixes, "/other/x.go")
	}
}

func TestCheckPathsRejectsDotDot(t *testing.T) {
	s := Scope{KeyID: "k_1", Paths: []string{"/hum/docs/"}, Ops: []string{OpRead}}
	d := CheckPaths(s, OpRead, "/hum/docs/../secret/k.txt")
	if d == nil || d.Code != apierr.PathForbidden || d.Path != "/hum/docs/../secret/k.txt" {
		t.Fatalf("CheckPaths with .. = %+v, want PATH_FORBIDDEN", d)
	}
}

func TestCheckOp(t *testing.T) {
	tests := []struct {
		name string
		ops  []string
		need string
		want apierr.Code // "" = allowed
	}{
		{"has read", []string{"read"}, OpRead, ""},
		{"read-only writes", []string{"read"}, OpWrite, apierr.OpForbidden},
		{"write without merge", []string{"read", "write"}, OpMerge, apierr.MergeNotAllowed},
		{"read-only merges", []string{"read"}, OpMerge, apierr.OpForbidden},
		{"merge ok", []string{"write", "merge"}, OpMerge, ""},
		{"no issue", []string{"read", "write", "merge"}, OpIssue, apierr.OpForbidden},
		{"no ops", nil, OpRead, apierr.OpForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := Scope{KeyID: "k_1", Paths: []string{"/hum/docs/"}, Ops: tt.ops}
			d := CheckOp(s, tt.need)
			if tt.want == "" {
				if d != nil {
					t.Fatalf("unexpected %v", d)
				}
				return
			}
			if d == nil || d.Code != tt.want {
				t.Fatalf("got %v, want %s", d, tt.want)
			}
			if d.Need != tt.need || d.KeyID != "k_1" || d.Path != "" ||
				len(d.KeyPaths) != 1 || d.KeyPaths[0] != "/hum/docs/" || len(d.KeyOps) != len(tt.ops) {
				t.Fatalf("details: %+v", d)
			}
		})
	}
}

func TestCheckPaths(t *testing.T) {
	s := Scope{KeyID: "k_1", Paths: []string{"/hum/docs/", "/hum/README.md"}, Ops: []string{"read", "write"}}
	tests := []struct {
		name     string
		op       string
		paths    []string
		want     apierr.Code
		wantPath string
	}{
		{"all covered", OpWrite, []string{"/hum/docs/a.md", "/hum/README.md"}, "", ""},
		{"none", OpWrite, nil, "", ""},
		{"second outside", OpWrite, []string{"/hum/docs/a.md", "/hum/src/main.go"}, apierr.PathForbidden, "/hum/src/main.go"},
		{"op first", OpMerge, []string{"/hum/src/main.go"}, apierr.MergeNotAllowed, ""},
		{"dir prefix wider than key", OpRead, []string{"/hum/"}, apierr.PathForbidden, "/hum/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := CheckPaths(s, tt.op, tt.paths...)
			if tt.want == "" {
				if d != nil {
					t.Fatalf("unexpected %v", d)
				}
				return
			}
			if d == nil || d.Code != tt.want || d.Path != tt.wantPath || d.Need != tt.op {
				t.Fatalf("got %+v", d)
			}
		})
	}
}

func TestCheckNarrower(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)
	earlier := now.Add(-time.Hour)
	parent := Scope{KeyID: "k_p", Paths: []string{"/hum/"}, Ops: []string{"read", "write", "issue"}}
	tests := []struct {
		name      string
		parent    Scope
		parentExp *time.Time
		paths     []string
		ops       []string
		childExp  *time.Time
		want      apierr.Code
		wantPath  string
		wantNeed  string
	}{
		{"narrower ok", parent, &now, []string{"/hum/docs/", "/hum/a.go"}, []string{"read"}, &earlier, "", "", ""},
		{"same is ok", parent, &now, []string{"/hum/"}, []string{"read", "write", "issue"}, &now, "", "", ""},
		{"parent never expires", parent, nil, []string{"/hum/docs/"}, []string{"read"}, nil, "", "", ""},
		{"parent lacks issue", Scope{KeyID: "k_p", Paths: []string{"/"}, Ops: []string{"read"}}, nil, []string{"/hum/"}, []string{"read"}, nil, apierr.OpForbidden, "", "issue"},
		{"wider path", parent, nil, []string{"/hum/docs/", "/other/"}, []string{"read"}, nil, apierr.PathForbidden, "/other/", "issue"},
		{"root from subdir", parent, nil, []string{"/"}, []string{"read"}, nil, apierr.PathForbidden, "/", "issue"},
		{"extra op", parent, nil, []string{"/hum/"}, []string{"read", "merge"}, nil, apierr.OpForbidden, "", "merge"},
		{"expires later", parent, &now, []string{"/hum/"}, []string{"read"}, &later, apierr.InvalidArgument, "", ""},
		{"no expiry under expiring parent", parent, &now, []string{"/hum/"}, []string{"read"}, nil, apierr.InvalidArgument, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := CheckNarrower(tt.parent, tt.parentExp, tt.paths, tt.ops, tt.childExp)
			if tt.want == "" {
				if d != nil {
					t.Fatalf("unexpected %v", d)
				}
				return
			}
			if d == nil || d.Code != tt.want || d.Path != tt.wantPath || d.Need != tt.wantNeed || d.KeyID != "k_p" {
				t.Fatalf("got %+v", d)
			}
		})
	}
}
