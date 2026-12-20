package api

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"testing"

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

func newMaskedHarness(t *testing.T, snap core.PolicySnapshot, err error) (*harness, *policyCore, *syncBuf) {
	h := newHarness(t)
	pc := &policyCore{fakeCore: h.core, snap: snap, err: err}
	buf := &syncBuf{}
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.srv = New(Config{Core: pc, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: log})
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

func TestMaskedPathToken(t *testing.T) {
	a := maskedPath("/hum/secret/plan.md", "restricted")
	if !strings.HasPrefix(a, "[restricted:sha256:") || len(a) != len("[restricted:sha256:]")+maskedPathLen {
		t.Fatalf("token %q", a)
	}
	if a != maskedPath("/hum/secret/plan.md", "restricted") {
		t.Fatal("token is not stable")
	}
	if maskedPath("/hum/secret/", "restricted") != maskedPath("/hum/secret", "restricted") {
		t.Fatal("directory with and without slash differ")
	}
	if a == maskedPath("/hum/secret/plan2.md", "restricted") {
		t.Fatal("different paths give one token")
	}
}

func TestMaskTokens(t *testing.T) {
	lv := func(p string) (string, bool) {
		if strings.HasPrefix(p, "/hum/secret/") || p == "/hum/secret" {
			return "restricted", true
		}
		return "", false
	}
	for _, c := range []struct{ in, want string }{
		{"no paths here", "no paths here"},
		{"read /hum/open/a.md failed", "read /hum/open/a.md failed"},
		{"read /hum/secret/a.md: boom", "read " + maskedPath("/hum/secret/a.md", "restricted") + ": boom"},
		{`key (path)=(/hum/secret/a.md) exists`, "key (path)=(" + maskedPath("/hum/secret/a.md", "restricted") + ") exists"},
		{`"/hum/secret/a.md","/hum/open/b"`, `"` + maskedPath("/hum/secret/a.md", "restricted") + `","/hum/open/b"`},
		{"dir /hum/secret.", "dir " + maskedPath("/hum/secret", "restricted") + "."},
		{"root / only", "root / only"},
	} {
		if got := maskTokens(c.in, lv); got != c.want {
			t.Errorf("maskTokens(%q) = %q, want %q", c.in, got, c.want)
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
		!strings.Contains(out, maskedPath("/hum/secret", "restricted")) ||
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
	if out := buf.String(); strings.Contains(out, "/hum/secret") || !strings.Contains(out, maskedPath("/hum/secret/b.md", "unknown")) {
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
