package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Concealed paths in humd's run log (13.4 遮蔽, last item; #118 I-7).

// prefixSnap is a PolicySnapshot from a prefix -> level map: the longest
// matching prefix wins, else level 1 (internal).
type prefixSnap map[string]core.Level

func (p prefixSnap) LevelOf(path string) core.Level {
	best, lvl := -1, core.Level(1)
	for pre, l := range p {
		if strings.HasPrefix(path, pre) && len(pre) > best {
			best, lvl = len(pre), l
		}
	}
	return lvl
}

func (prefixSnap) AgentRule(string) (core.AgentRead, map[string]string) {
	return core.AgentAllow, nil
}

func (prefixSnap) Version() int64 { return 1 }

// policyCore is the fake core with a Policy method (core.PolicyReader).
type policyCore struct {
	*fakeCore
	mu    sync.Mutex
	snap  core.PolicySnapshot
	err   error
	reads int
}

func (p *policyCore) Policy(context.Context) (core.PolicySnapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	return p.snap, p.err
}

func (p *policyCore) set(snap core.PolicySnapshot, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.snap, p.err = snap, err
}

// secretPolicy: /hum/secret/ is restricted (level 2, concealed in the
// default level config), the rest of /hum/ is internal.
var secretPolicy = prefixSnap{"/hum/secret/": 2}

// testMaskKey is the LogMaskKey of newMaskedHarness.
var testMaskKey = []byte("hum-test-log-mask-key-0123456789")

// maskedPath is the token newMaskedHarness logs for a concealed path.
func maskedPath(path, level string) string {
	return "[masked:" + level + ":" + MaskPath(testMaskKey, path) + "]"
}

func newMaskedHarness(t *testing.T, snap core.PolicySnapshot, err error) (*harness, *policyCore, *syncBuf) {
	h := newHarness(t)
	pc := &policyCore{fakeCore: h.core, snap: snap, err: err}
	buf := &syncBuf{}
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.srv = New(Config{Core: pc, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: log, LogMaskKey: testMaskKey})
	return h, pc, buf
}

func assertNoSecret(t *testing.T, out string, names ...string) {
	t.Helper()
	for _, n := range names {
		if strings.Contains(out, n) {
			t.Fatalf("log carries concealed name %q:\n%s", n, out)
		}
	}
}

func TestMaskPathIsKeyed(t *testing.T) {
	a := MaskPath(testMaskKey, "/hum/secret/plan.md")
	if len(a) != maskedPathLen || strings.Trim(a, "0123456789abcdef") != "" {
		t.Fatalf("MaskPath = %q", a)
	}
	if a != MaskPath(testMaskKey, "/hum/secret/plan.md") {
		t.Fatal("not stable")
	}
	if MaskPath(testMaskKey, "/hum/secret/") != MaskPath(testMaskKey, "/hum/secret") {
		t.Fatal("directory with and without slash differ")
	}
	if a == MaskPath(testMaskKey, "/hum/secret/plan2.md") {
		t.Fatal("different paths give one token")
	}
	if a == MaskPath([]byte("another key"), "/hum/secret/plan.md") {
		t.Fatal("token does not depend on the key")
	}
	// Not the unkeyed hash a dictionary could be checked against.
	sum := sha256.Sum256([]byte("/hum/secret/plan.md"))
	if a == hex.EncodeToString(sum[:])[:maskedPathLen] {
		t.Fatal("token is plain sha256")
	}
	if tok := maskedPath("/hum/secret/plan.md", "restricted"); !strings.HasPrefix(tok, "[masked:restricted:") || !strings.HasSuffix(tok, a+"]") {
		t.Fatalf("token %q", tok)
	}
}

// Without Config.LogMaskKey each Server draws its own key: stable within
// the server, unrelated across servers (restarts), warned about once.
func TestLogMaskRandomKey(t *testing.T) {
	mk := func() (*Server, *syncBuf) {
		buf := &syncBuf{}
		h := newHarness(t)
		pc := &policyCore{fakeCore: h.core, snap: secretPolicy}
		return New(Config{Core: pc, MemoryIdem: true, Logger: slog.New(slog.NewTextHandler(buf, nil))}), buf
	}
	s1, buf := mk()
	s2, _ := mk()
	if !s1.maskKeyRandom || len(s1.maskKey) != 32 {
		t.Fatalf("no random key: %d bytes, random=%v", len(s1.maskKey), s1.maskKeyRandom)
	}
	err := errors.New("read /hum/secret/plan.md")
	a, b := s1.MaskError(err), s1.MaskError(err)
	if a != b || strings.Contains(a, "/hum/secret") || !strings.HasPrefix(a, "read [masked:restricted:") {
		t.Fatalf("same server: %q, %q", a, b)
	}
	if a == s2.MaskError(err) {
		t.Fatal("two servers without a key give one token")
	}
	if a == "read "+maskedPath("/hum/secret/plan.md", "restricted") {
		t.Fatal("random key is the test key")
	}
	if n := strings.Count(buf.String(), "log mask key not set"); n != 1 {
		t.Fatalf("random key warned %d times:\n%s", n, buf.String())
	}
	// A configured key is used and not warned about.
	h, _, mbuf := newMaskedHarness(t, secretPolicy, nil)
	if got := h.srv.MaskError(err); h.srv.maskKeyRandom || got != "read "+maskedPath("/hum/secret/plan.md", "restricted") {
		t.Fatalf("configured key not used: %q", got)
	}
	if strings.Contains(mbuf.String(), "log mask key not set") {
		t.Fatal("configured key warned about")
	}
}

func TestMaskTokens(t *testing.T) {
	lv := func(p string) (string, bool) {
		switch {
		case strings.HasPrefix(p, "/hum/secret/") || p == "/hum/secret":
			return "restricted", true
		case strings.HasPrefix(p, "/hum/q3 board, notes/") || p == "/hum/q3 board, notes":
			return "restricted", true
		}
		return "", false
	}
	tok := func(p, l string) string { return "<" + l + ":" + p + ">" }
	for _, c := range []struct{ in, want string }{
		{"no paths here", "no paths here"},
		{"read /hum/open/a.md failed", "read /hum/open/a.md failed"},
		{"read /hum/secret/a.md: boom", "read <restricted:/hum/secret/a.md>: boom"},
		// A name below a concealed directory may hold a bracket, so the
		// mask goes past it (fail closed).
		{`key (path)=(/hum/secret/a.md) exists`, "key (path)=(<restricted:/hum/secret/a.md) exists>"},
		{`"/hum/secret/a.md","/hum/open/b"`, `"<restricted:/hum/secret/a.md>","/hum/open/b"`},
		{"dir /hum/secret.", "dir <restricted:/hum/secret>."},
		{"root / only", "root / only"},
		// JSON inside a JSON string: the escaped quote ends the path and
		// its backslash is not hashed with it.
		{`detail "{\"path\":\"/hum/secret/a.md\",\"x\":1}"`, `detail "{\"path\":\"<restricted:/hum/secret/a.md>\",\"x\":1}"`},
		{`[\"/hum/secret/q3 notes.md\",\"/hum/open/b c.md\"]`, `[\"<restricted:/hum/secret/q3 notes.md>\",\"/hum/open/b c.md\"]`},
		// Commas: one path ends where the next starts.
		{"lock /hum/secret/a.md,/hum/open/b.md", "lock <restricted:/hum/secret/a.md>,/hum/open/b.md"},
		{"paths /hum/open/b.md, /hum/secret/a.md, done", "paths /hum/open/b.md, <restricted:/hum/secret/a.md, done>"},
		{"lock /hum/secret/a,b.md: busy", "lock <restricted:/hum/secret/a,b.md>: busy"},
		// Spaces: a name with a space in a concealed directory is masked
		// whole, through to the end of the run (fail closed).
		{"read /hum/secret/q3 plan.md: boom", "read <restricted:/hum/secret/q3 plan.md>: boom"},
		{"object /hum/secret/a.md under /hum/open/x", "object <restricted:/hum/secret/a.md under> /hum/open/x"},
		// A concealed directory whose own name has a space and a comma is
		// found as the policy's prefix, not cut at the first space.
		{"lock /hum/q3 board, notes/plan.md: busy", "lock <restricted:/hum/q3 board, notes/plan.md>: busy"},
		{"dir /hum/q3 board, notes; retry", "dir <restricted:/hum/q3 board, notes; retry>"},
		// Paths on open levels with spaces stay as they are.
		{"read /hum/open/a b.md: boom", "read /hum/open/a b.md: boom"},
		// A URL after a path ends the path's run: its "//" does not make
		// the open path before it look concealed.
		{"read /hum/open/a.md via http://host/x: boom", "read /hum/open/a.md via http://host/x: boom"},
		// Relative paths are not recognised (core logs absolute paths
		// only); "/secret/a.md" is not under a concealed prefix.
		{"read hum/secret/a.md", "read hum/secret/a.md"},
	} {
		if got := maskTokens(c.in, lv, tok); got != c.want {
			t.Errorf("maskTokens(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

// concealedSpecialDirs are concealed directories whose names hold a
// character a run stops at. pgcore refuses only backslashes and control
// characters in a path (normPath), so each is a valid, common name.
var concealedSpecialDirs = []string{
	"/hum/R&D/", "/hum/salary (2026)/", "/hum/[draft]/", "/hum/a=b/", "/hum/q#4/",
	"/hum/it's/", "/hum/a;b/", "/hum/x: y/", "/hum/a|b/", "/hum/<x>/", "/hum/a?b/",
	"/hum/{x}/", "/hum/a`b/",
}

// A concealed directory whose name holds a hard-stop character is found as
// the policy's prefix: the run is not cut where the character is (#193
// review: "merge /hum/R&D/plan.md: boom" was logged as it is).
func TestMaskTokensSpecialDirNames(t *testing.T) {
	// Like the real levelName: a name without its slash is looked up as a
	// directory too.
	lv := func(p string) (string, bool) {
		for _, d := range concealedSpecialDirs {
			if strings.HasPrefix(p, d) || p+"/" == d {
				return "restricted", true
			}
		}
		return "", false
	}
	tok := func(p, l string) string { return "<" + l + ":" + p + ">" }
	// hidden shows only the masked part's length, so a leak of the name
	// can be told from the token itself.
	hidden := func(p, l string) string { return fmt.Sprintf("<%s:%d>", l, len(p)) }
	for _, d := range concealedSpecialDirs {
		name := strings.TrimSuffix(strings.TrimPrefix(d, "/hum/"), "/")
		for _, in := range []string{
			"merge " + d + "plan.md: boom",
			fmt.Sprintf("copy %q: boom", d+"plan.md"),
			"paths " + d + "plan.md and /hum/open/a.md",
		} {
			got := maskTokens(in, lv, hidden)
			if strings.Contains(got, name) || strings.Contains(got, "plan.md") {
				t.Errorf("maskTokens(%q) leaks the name:\n got %q", in, got)
			}
			if !strings.Contains(got, "<restricted:") {
				t.Errorf("maskTokens(%q) has no token: %q", in, got)
			}
			if strings.Contains(in, "/hum/open/a.md") && !strings.Contains(got, "/hum/open/a.md") {
				t.Errorf("maskTokens(%q) masked the open path too: %q", in, got)
			}
		}
	}
	// The masked part ends at the next space or quote after the concealed
	// prefix, and the ": " of a wrapped error is kept.
	for _, c := range []struct{ in, want string }{
		{"merge /hum/R&D/plan.md: boom", "merge <restricted:/hum/R&D/plan.md>: boom"},
		{`copy "/hum/R&D/plan.md": boom`, `copy "<restricted:/hum/R&D/plan.md>": boom`},
		{"dir /hum/salary (2026)/ gone", "dir <restricted:/hum/salary (2026)/ gone>"},
		// Named without its slash: the real levelName looks the name up as a
		// directory too.
		{"dir /hum/R&D: gone", "dir <restricted:/hum/R&D>: gone"},
		{"dir /hum/salary (2026): gone", "dir <restricted:/hum/salary (2026)>: gone"},
		{"read /hum/open/R&D/a.md ok", "read /hum/open/R&D/a.md ok"},
	} {
		if got := maskTokens(c.in, lv, tok); got != c.want {
			t.Errorf("maskTokens(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

// specialChildNames are names below a concealed directory that hold a
// hard-stop character or a space (#193 second review).
var specialChildNames = []string{
	"R&D/plan.md", "it's.md", "a (1).md", "[x].md", "a=b.md", "q#4.md", "a;b.md",
	"x?y.md", "a|b.md", "<x>.md", "{x}.md", "my plan.md", "q3 board/plan.md",
}

// nameParts are the parts of a relative name that must not be logged: its
// "/"- and space-separated words, longer than one byte (one letter can be
// part of a token's hex hash).
func nameParts(n string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(n, func(r rune) bool { return r == '/' || r == ' ' }) {
		if len(p) > 1 {
			out = append(out, p)
		}
	}
	return out
}

// A name below a concealed directory is masked whole, whatever it holds,
// under a plain concealed directory and under one with a hard stop in its
// own name.
func TestMaskTokensSpecialChildNames(t *testing.T) {
	lv := func(p string) (string, bool) {
		for _, d := range append([]string{"/hum/secret/"}, concealedSpecialDirs...) {
			if strings.HasPrefix(p, d) || p+"/" == d {
				return "restricted", true
			}
		}
		return "", false
	}
	hidden := func(p, l string) string { return fmt.Sprintf("<%s:%d>", l, len(p)) }
	for _, dir := range []string{"/hum/secret/", "/hum/R&D/", "/hum/salary (2026)/"} {
		for _, n := range specialChildNames {
			for _, in := range []string{
				"merge " + dir + n + ": boom",
				fmt.Sprintf("copy %q: boom", dir+n),
			} {
				got := maskTokens(in, lv, hidden)
				for _, part := range nameParts(n) {
					if strings.Contains(got, part) {
						t.Errorf("maskTokens(%q) leaks %q: %q", in, part, got)
					}
				}
				if !strings.HasSuffix(got, ": boom") {
					t.Errorf("maskTokens(%q) lost the error after the path: %q", in, got)
				}
			}
		}
	}
}

// quotedNameDirs are concealed directories whose names %q escapes: a
// double quote (\") and a full-width space (\u3000).
var quotedNameDirs = []string{"/hum/a\"b/", "/hum/q3\u3000board/"}

// leaksName reports whether text holds name as it is or as %q writes it.
func leaksName(text, name string) bool {
	q := strconv.Quote(name)
	return strings.Contains(text, name) || strings.Contains(text, q[1:len(q)-1])
}

// A name %q escapes is unquoted before it is looked up, and the mask goes
// on past escapes (Airing on #193: "/hum/a\"b/" and a full-width space
// leaked in %q form; a quoted file name leaked its second half).
func TestMaskTokensQuotedNames(t *testing.T) {
	lv := func(p string) (string, bool) {
		for _, d := range append([]string{"/hum/secret/"}, quotedNameDirs...) {
			if strings.HasPrefix(p, d) || p+"/" == d {
				return "restricted", true
			}
		}
		return "", false
	}
	hidden := func(p, l string) string { return fmt.Sprintf("<%s:%d>", l, len(p)) }
	for _, dir := range append([]string{"/hum/secret/"}, quotedNameDirs...) {
		for _, n := range []string{"plan.md", `say "hi" now.md`, "a\u3000b.md"} {
			p := dir + n
			for _, in := range []string{
				"merge " + p + ": boom",
				fmt.Sprintf("copy %q: boom", p),
				fmt.Sprintf("copy %q, then %q: boom", p, "/hum/open/x.md"),
			} {
				got := maskTokens(in, lv, hidden)
				for _, part := range append(nameParts(n), strings.TrimSuffix(strings.TrimPrefix(dir, "/hum/"), "/")) {
					if leaksName(got, part) {
						t.Errorf("maskTokens(%q) leaks %q: %q", in, part, got)
					}
				}
				if !strings.HasSuffix(got, ": boom") {
					t.Errorf("maskTokens(%q) lost the error after the path: %q", in, got)
				}
				if strings.Contains(in, "/hum/open/x.md") && !strings.Contains(got, "/hum/open/x.md") {
					t.Errorf("maskTokens(%q) masked the open path too: %q", in, got)
				}
			}
		}
	}
}

// One line of many paths costs lookups in proportion to the paths, not
// their square (#193 second review: 4 KB took a second, 100 KB 74 s).
func TestMaskTokensLongLine(t *testing.T) {
	calls := 0
	lv := func(p string) (string, bool) {
		calls++
		if strings.HasPrefix(p, "/hum/secret/") {
			return "restricted", true
		}
		return "", false
	}
	tok := func(p, l string) string { return "<" + l + ">" }
	var line strings.Builder
	for k := 0; k < 400; k++ {
		fmt.Fprintf(&line, "/hum/f%03d.md ", k)
	}
	t0 := time.Now()
	got := maskTokens(line.String(), lv, tok)
	if d := time.Since(t0); d > 10*time.Millisecond {
		t.Errorf("400 paths (%d bytes) took %v", line.Len(), d)
	}
	if calls > 8*400 {
		t.Errorf("400 paths cost %d lookups", calls)
	}
	if got != line.String() {
		t.Error("open paths changed")
	}

	// Past maxMaskLookups every further path is masked (fail closed), and
	// a 100 KB line stays cheap.
	calls = 0
	line.Reset()
	for line.Len() < 100<<10 {
		line.WriteString("/hum/a/b/c.md /hum/secret/x.md ")
	}
	t0 = time.Now()
	got = maskTokens(line.String(), lv, tok)
	if d := time.Since(t0); d > time.Second {
		t.Errorf("100 KB line took %v", d)
	}
	if calls > maxMaskLookups {
		t.Errorf("%d lookups, want at most %d", calls, maxMaskLookups)
	}
	if strings.Contains(got, "/hum/secret") {
		t.Error("a concealed path is left in the 100 KB line")
	}
	if !strings.Contains(got, "<unknown>") {
		t.Error("paths past the lookup limit are not masked as unknown")
	}
}

// MaskError masks a concealed path with a hard-stop character in its
// directory's name in an error that only core built (the merge cause,
// pgcore/merge.go: "merge "+path): the request has no path to replace.
func TestMaskErrorSpecialDirNames(t *testing.T) {
	snap := prefixSnap{}
	for _, d := range concealedSpecialDirs {
		snap[d] = 2
	}
	snap["/hum/secret/"] = 2
	for _, d := range quotedNameDirs {
		snap[d] = 2
	}
	h, _, _ := newMaskedHarness(t, snap, nil)
	for _, d := range quotedNameDirs {
		for _, err := range []error{
			fmt.Errorf("copy %q: %w", d+`say "hi".md`, errors.New("boom")),
			fmt.Errorf("merge %s: %w", d+"plan.md", errors.New("boom")),
		} {
			got := h.srv.MaskError(err)
			for _, part := range []string{strings.TrimSuffix(strings.TrimPrefix(d, "/hum/"), "/"), "say", "plan.md"} {
				if leaksName(got, part) {
					t.Fatalf("MaskError(%q) leaks %q: %q", err, part, got)
				}
			}
		}
	}
	for _, n := range specialChildNames {
		for _, dir := range []string{"/hum/secret/", "/hum/R&D/"} {
			got := h.srv.MaskError(fmt.Errorf("merge %s: %w", dir+n, errors.New("boom")))
			assertNoSecret(t, got, nameParts(n)...)
		}
	}
	for _, d := range []string{"/hum/R&D", "/hum/salary (2026)"} {
		got := h.srv.MaskError(fmt.Errorf("dir %s: %w", d, errors.New("gone")))
		assertNoSecret(t, got, strings.TrimPrefix(d, "/hum/"))
	}
	for _, d := range concealedSpecialDirs {
		name := strings.TrimSuffix(strings.TrimPrefix(d, "/hum/"), "/")
		for _, err := range []error{
			fmt.Errorf("merge %s: %w", d+"plan.md", errors.New("boom")),
			fmt.Errorf("copy %q: %w", d+"plan.md", errors.New("boom")),
		} {
			got := h.srv.MaskError(err)
			assertNoSecret(t, got, name, "plan.md")
			if !strings.Contains(got, "[masked:restricted:") || !strings.Contains(got, "boom") {
				t.Fatalf("MaskError(%q) = %q", err, got)
			}
		}
	}
}

// A 5xx log line masks concealed paths in the message and the cause, and
// leaves other paths as they are.
func TestServerErrorLogMasksConcealedPaths(t *testing.T) {
	h, _, buf := newMaskedHarness(t, secretPolicy, nil)
	h.core.readFiles = func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error) {
		return core.ReadFilesResult{}, &core.Error{Code: apierr.Internal, Message: "cannot read /hum/secret/plan.md",
			Cause: errors.New("object for /hum/secret/plan.md under /hum/secret missing; /hum/open/a.md fine")}
	}
	r := h.do("GET", "/api/v1/files?path="+url.QueryEscape("/hum/secret/plan.md"), secretAdmin, "", nil, "X-Request-Id", "req-mask-1")
	r.errObj(t, 500, apierr.Internal)
	out := buf.String()
	assertNoSecret(t, out, "secret/plan", "/hum/secret", "plan.md")
	if !strings.Contains(out, maskedPath("/hum/secret/plan.md", "restricted")) ||
		!strings.Contains(out, maskedPath("/hum/secret missing", "restricted")) ||
		!strings.Contains(out, "/hum/open/a.md") || !strings.Contains(out, "request_id=req-mask-1") {
		t.Fatalf("log line not masked as expected:\n%s", out)
	}
}

// Paths from the request body are masked whole, spaces included.
func TestWriteErrorLogMasksBodyPaths(t *testing.T) {
	h, _, buf := newMaskedHarness(t, secretPolicy, nil)
	h.core.openDraft = func(core.Caller, core.OpenDraftRequest) (core.OpenDraftResult, error) {
		return core.OpenDraftResult{}, errors.New("tx: cannot lock /hum/secret/q3 board notes/ for /hum/open/")
	}
	r := h.do("POST", "/api/v1/drafts", secretAdmin, "lm1", map[string]any{"title": "t", "paths": []string{"/hum/secret/q3 board notes/", "/hum/open/"}})
	r.errObj(t, 500, apierr.Internal)
	out := buf.String()
	assertNoSecret(t, out, "/hum/secret", "board notes", "q3")
	if !strings.Contains(out, maskedPath("/hum/secret/q3 board notes/", "restricted")) || !strings.Contains(out, "/hum/open/") {
		t.Fatalf("write 5xx not masked:\n%s", out)
	}
}

// A panic line masks the panic value and the URL path.
func TestPanicLogMasksConcealedPaths(t *testing.T) {
	h, _, buf := newMaskedHarness(t, secretPolicy, nil)
	h.core.readFiles = func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error) {
		panic("nil blob for /hum/secret/keys.txt")
	}
	h.do("GET", "/api/v1/files?path=/hum/secret/keys.txt", secretAdmin, "", nil).errObj(t, 500, apierr.Internal)
	out := buf.String()
	assertNoSecret(t, out, "/hum/secret", "keys.txt")
	if !strings.Contains(out, "panic serving request") || !strings.Contains(out, maskedPath("/hum/secret/keys.txt", "restricted")) {
		t.Fatalf("panic not logged masked:\n%s", out)
	}

	// An unknown endpoint under a concealed-looking name: the URL path is
	// a "/"-led run of the panic line too.
	buf.b.Reset()
	h.core.readFiles = func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error) {
		panic(errors.New("boom"))
	}
	h.do("GET", "/api/v1/files?path=/hum/open/a.md", secretAdmin, "", nil).errObj(t, 500, apierr.Internal)
	if out := buf.String(); !strings.Contains(out, "path=/api/v1/files") || !strings.Contains(out, "boom") {
		t.Fatalf("panic on a non-concealed request changed:\n%s", out)
	}
}

// Without a readable policy every path-like run is masked ("unknown");
// after one successful read the last policy is used.
func TestLogMaskWithoutPolicy(t *testing.T) {
	h, pc, buf := newMaskedHarness(t, nil, errors.New("pg down"))
	h.core.readFiles = func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error) {
		return core.ReadFilesResult{}, &core.Error{Code: apierr.Internal, Message: "internal error",
			Cause: errors.New("read /hum/open/a.md and /hum/secret/b.md")}
	}
	h.do("GET", "/api/v1/files?path=/hum/open/a.md", secretAdmin, "", nil).errObj(t, 500, apierr.Internal)
	out := buf.String()
	assertNoSecret(t, out, "/hum/secret", "/hum/open")
	if !strings.Contains(out, maskedPath("/hum/secret/b.md", "unknown")) || !strings.Contains(out, maskedPath("/hum/open/a.md", "unknown")) {
		t.Fatalf("no policy: not masked closed:\n%s", out)
	}

	pc.set(secretPolicy, nil)
	h.do("GET", "/api/v1/files?path=/hum/open/a.md", secretAdmin, "", nil).errObj(t, 500, apierr.Internal)
	pc.set(nil, errors.New("pg down again"))
	buf.b.Reset()
	h.do("GET", "/api/v1/files?path=/hum/open/a.md", secretAdmin, "", nil).errObj(t, 500, apierr.Internal)
	out = buf.String()
	assertNoSecret(t, out, "/hum/secret")
	if !strings.Contains(out, "/hum/open/a.md") || !strings.Contains(out, maskedPath("/hum/secret/b.md", "restricted")) {
		t.Fatalf("last policy not used:\n%s", out)
	}
}

// A core without Policy (a wiring the API does not require) masks closed.
func TestLogMaskCoreWithoutPolicyReader(t *testing.T) {
	h, buf := newLoggedHarness(t)
	h.core.readFiles = func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error) {
		return core.ReadFilesResult{}, &core.Error{Code: apierr.Internal, Message: "internal error", Cause: errors.New("read /hum/secret/b.md")}
	}
	h.do("GET", "/api/v1/files?path=/hum/secret/b.md", secretAdmin, "", nil).errObj(t, 500, apierr.Internal)
	want := h.srv.maskedPath("/hum/secret/b.md", "unknown")
	if out := buf.String(); strings.Contains(out, "/hum/secret") || !strings.Contains(out, want) {
		t.Fatalf("core without Policy: %s", out)
	}
}

// A level config without concealed levels masks nothing and does not read
// the policy.
func TestLogMaskNoConcealedLevel(t *testing.T) {
	h, pc, buf := newMaskedHarness(t, secretPolicy, nil)
	h.core.levels = func() core.LevelConfig {
		return core.LevelConfig{Levels: []core.LevelDef{{ID: 0, Name: "public"}, {ID: 1, Name: "internal"}, {ID: 2, Name: "restricted"}}, Default: 1, KeyDefault: 1}
	}
	h.core.readFiles = func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error) {
		return core.ReadFilesResult{}, &core.Error{Code: apierr.Internal, Message: "internal error", Cause: errors.New("read /hum/secret/b.md")}
	}
	h.do("GET", "/api/v1/files?path=/hum/secret/b.md", secretAdmin, "", nil).errObj(t, 500, apierr.Internal)
	if out := buf.String(); !strings.Contains(out, "read /hum/secret/b.md") {
		t.Fatalf("non-concealed level masked: %s", out)
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.reads != 0 {
		t.Fatalf("policy read %d times with no concealed level", pc.reads)
	}
}

// What the client gets is not changed by masking: the response keeps its
// message (4xx/5xx bodies are core's, filtered by core's own 13.3 rules).
func TestLogMaskDoesNotChangeResponse(t *testing.T) {
	h, _, _ := newMaskedHarness(t, secretPolicy, nil)
	h.core.readFiles = func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error) {
		return core.ReadFilesResult{}, &core.Error{Code: apierr.Internal, Message: "cannot read /hum/secret/plan.md"}
	}
	e := h.do("GET", "/api/v1/files?path=/hum/secret/plan.md", secretAdmin, "", nil).errObj(t, 500, apierr.Internal)
	if e["message"] != "cannot read /hum/secret/plan.md" {
		t.Fatalf("response message changed: %v", e["message"])
	}
}

// slowPolicyCore's Policy blocks until its context ends (a PG that hangs).
type slowPolicyCore struct {
	*policyCore
	slow bool
}

func (p *slowPolicyCore) Policy(ctx context.Context) (core.PolicySnapshot, error) {
	p.mu.Lock()
	slow := p.slow
	p.mu.Unlock()
	if slow {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return p.policyCore.Policy(ctx)
}

func (p *slowPolicyCore) setSlow(v bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.slow = v
}

func (p *slowPolicyCore) readCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads
}

// The policy read of a log line gives up after policyLookupTimeout (200ms)
// and falls back to the last policy, or masks everything without one; a
// policy read less than policyTTL ago is reused without reading.
func TestLogMaskPolicyTimeoutAndCache(t *testing.T) {
	h := newHarness(t)
	pc := &slowPolicyCore{policyCore: &policyCore{fakeCore: h.core, snap: secretPolicy}, slow: true}
	s := New(Config{Core: pc, MemoryIdem: true, LogMaskKey: testMaskKey, Logger: slog.New(slog.NewTextHandler(&syncBuf{}, nil))})
	if policyLookupTimeout != 200*time.Millisecond || s.policyTimeout != policyLookupTimeout {
		t.Fatalf("policy lookup timeout %v", s.policyTimeout)
	}
	err := errors.New("read /hum/open/a.md and /hum/secret/b.md")

	// Hanging read, no cache: fail closed, within the timeout.
	t0 := time.Now()
	got := s.MaskError(err)
	if d := time.Since(t0); d < policyLookupTimeout || d > 2*time.Second {
		t.Fatalf("hanging policy read took %v", d)
	}
	if got != "read "+maskedPath("/hum/open/a.md and", "unknown")+" "+maskedPath("/hum/secret/b.md", "unknown") {
		t.Fatalf("no policy: %q", got)
	}

	// A good read is cached and reused while fresh.
	pc.setSlow(false)
	want := "read /hum/open/a.md and " + maskedPath("/hum/secret/b.md", "restricted")
	if got := s.MaskError(err); got != want {
		t.Fatalf("with policy: %q", got)
	}
	reads := pc.readCount()
	pc.setSlow(true)
	t0 = time.Now()
	if got := s.MaskError(err); got != want || time.Since(t0) > 100*time.Millisecond {
		t.Fatalf("fresh cache not used: %q after %v", got, time.Since(t0))
	}
	if n := pc.readCount(); n != reads {
		t.Fatalf("policy read again within the TTL: %d -> %d", reads, n)
	}

	// Stale cache and a hanging read: the cache is used after the timeout.
	s.policyTTL = 0
	if got := s.MaskError(err); got != want {
		t.Fatalf("stale cache not used on timeout: %q", got)
	}
}

// MaskError is the masker for lines outside a request (humd's loops).
func TestMaskError(t *testing.T) {
	h, _, _ := newMaskedHarness(t, secretPolicy, nil)
	if h.srv.MaskError(nil) != "" {
		t.Fatal("nil error")
	}
	err := fmt.Errorf("reclassify step: copy %q: %w", "/hum/secret/q3 plan.md", errors.New("pg: deadlock on /hum/open/a.md"))
	got := h.srv.MaskError(err)
	assertNoSecret(t, got, "/hum/secret", "q3", "plan.md")
	if !strings.Contains(got, maskedPath("/hum/secret/q3 plan.md", "restricted")) || !strings.Contains(got, "/hum/open/a.md") {
		t.Fatalf("MaskError = %q", got)
	}
}
