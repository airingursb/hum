package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// Masking concealed paths in humd's own log (13.4 遮蔽, last item).
//
// humd's run log must not carry the name of a path whose level is concealed
// (conceal: true in the level config): such a path is written as
// "[<level name>:sha256:<first 16 hex of sha256(path)>]" instead, so the same
// path gives the same token on every line and an operator who knows the path
// can find it with "printf %s /repo/dir | sha256sum". Paths on other levels
// are logged as they are. The audit log (13.6) keeps the original path; only
// admins read it.
//
// What is masked: every log line of this package that can carry a path,
// i.e. the 5xx line (message and internal cause), the panic line (URL path
// and panic value) and the idempotency settle line. A path is recognised two
// ways: every query value and every JSON string of the request body that
// starts with "/" (so a name with spaces is masked whole, also in its
// URL-escaped forms), and every "/"-led run of the text up to a space, quote
// or bracket. Each candidate's level comes from the current policy
// (core.PolicySnapshot.LevelOf). When the policy cannot be read and no
// earlier one was seen, every candidate is masked as level "unknown": a
// failed policy read is exactly when 5xx are logged, and guessing open would
// log the names the rule protects.

// policyReader is core.PolicyReader's Policy. The api Core interface does not
// require it, so test fakes need not implement it; humd's core does.
type policyReader interface {
	Policy(ctx context.Context) (core.PolicySnapshot, error)
}

// policyLookupTimeout bounds the policy read of one log line.
const policyLookupTimeout = 2 * time.Second

// maskedPathLen is how many hex digits of the path's sha256 are logged.
const maskedPathLen = 16

// logMask masks the paths of one request in log text. A nil *logMask masks
// nothing; copies of errorContext share one.
type logMask struct {
	s    *Server
	r    *http.Request // nil outside a request
	body []byte        // set once the handler read it
}

// newLogMask returns the mask for request r (nil r: no request values).
func (s *Server) newLogMask(r *http.Request) *logMask { return &logMask{s: s, r: r} }

// maskedPath is the log token of a concealed path.
func maskedPath(path, levelName string) string {
	sum := sha256.Sum256([]byte(hashForm(path)))
	return "[" + levelName + ":sha256:" + hex.EncodeToString(sum[:])[:maskedPathLen] + "]"
}

// hashForm is the form of a path that is hashed: a directory is hashed
// without its trailing slash, so "/r/d" and "/r/d/" give the same token.
func hashForm(p string) string {
	if len(p) > 1 {
		return strings.TrimSuffix(p, "/")
	}
	return p
}

// masker is the masking function of one log line: it reads the policy once
// and returns a function that masks a text.
func (m *logMask) masker() func(string) string {
	if m == nil || m.s == nil {
		return func(s string) string { return s }
	}
	lc := m.s.core.Levels()
	concealed := map[core.Level]string{}
	for _, d := range lc.Levels {
		if d.Conceal {
			concealed[d.ID] = d.Name
		}
	}
	if len(concealed) == 0 {
		return func(s string) string { return s }
	}
	snap := m.s.policySnapshot(m.r)

	// levelName says whether p is concealed and, if so, under which name.
	levelName := func(p string) (string, bool) {
		if snap == nil {
			return "unknown", true
		}
		if name, ok := concealed[snap.LevelOf(p)]; ok {
			return name, true
		}
		// A directory named without its slash ("/r/secret") is a file of
		// the parent to LevelOf; as a name in a log line it can be the
		// directory itself.
		if !strings.HasSuffix(p, "/") {
			if name, ok := concealed[snap.LevelOf(p+"/")]; ok {
				return name, true
			}
		}
		return "", false
	}

	// Whole request values first, longest first, so a path with spaces or
	// one that contains another is replaced as one.
	type repl struct{ from, to string }
	var known []repl
	for _, p := range m.requestPaths() {
		name, ok := levelName(p)
		if !ok {
			continue
		}
		tok := maskedPath(p, name)
		for _, f := range []string{p, url.QueryEscape(p), url.PathEscape(p)} {
			known = append(known, repl{f, tok})
		}
	}
	slices.SortStableFunc(known, func(a, b repl) int { return len(b.from) - len(a.from) })

	return func(text string) string {
		if !strings.Contains(text, "/") {
			return text
		}
		for _, k := range known {
			text = strings.ReplaceAll(text, k.from, k.to)
		}
		return maskTokens(text, levelName)
	}
}

// policySnapshot reads the current policy for a log line, falling back to
// the last one read. nil: none is available.
func (s *Server) policySnapshot(r *http.Request) core.PolicySnapshot {
	pr, ok := s.core.(policyReader)
	if !ok {
		return nil
	}
	ctx := context.Background()
	if r != nil {
		ctx = context.WithoutCancel(r.Context())
	}
	ctx, cancel := context.WithTimeout(ctx, policyLookupTimeout)
	defer cancel()
	snap, err := pr.Policy(ctx)
	if err == nil && snap != nil {
		s.lastPolicy.Store(&snap)
		return snap
	}
	if p := s.lastPolicy.Load(); p != nil {
		return *p
	}
	return nil
}

// requestPaths lists the request's query values and JSON body strings that
// start with "/".
func (m *logMask) requestPaths() []string {
	if m.r == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if len(s) > 1 && s[0] == '/' && len(s) <= maxLoggedPathLen && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if m.r.URL != nil {
		for _, vs := range m.r.URL.Query() {
			for _, v := range vs {
				add(v)
			}
		}
	}
	if len(m.body) > 0 && len(m.body) <= maxScannedBody {
		var v any
		if json.Unmarshal(m.body, &v) == nil {
			walkStrings(v, add)
		}
	}
	return out
}

// maxLoggedPathLen skips longer strings when collecting request paths:
// they are content (base64 may start with "/"), not paths.
const maxLoggedPathLen = 4096

// maxScannedBody: bodies above this are not decoded for paths on the error
// path (large writes carry inline content); their paths are still masked by
// maskTokens when they appear in the text.
const maxScannedBody = 1 << 20

func walkStrings(v any, f func(string)) {
	switch x := v.(type) {
	case string:
		f(x)
	case []any:
		for _, e := range x {
			walkStrings(e, f)
		}
	case map[string]any:
		for _, e := range x {
			walkStrings(e, f)
		}
	}
}

// maskTokens replaces each "/"-led run of text that is a concealed path.
// Trailing punctuation (".,:;!") is not part of the path.
func maskTokens(text string, levelName func(string) (string, bool)) string {
	var b strings.Builder
	i := 0
	for i < len(text) {
		j := strings.IndexByte(text[i:], '/')
		if j < 0 {
			break
		}
		start := i + j
		end := start
		for end < len(text) && !isTokenStop(text[end]) {
			end++
		}
		tok := text[start:end]
		path := strings.TrimRight(tok, ".,:;!")
		if path == "/" || path == "" {
			b.WriteString(text[i:end])
			i = end
			continue
		}
		b.WriteString(text[i:start])
		if name, ok := levelName(path); ok {
			b.WriteString(maskedPath(path, name))
			b.WriteString(tok[len(path):])
		} else {
			b.WriteString(tok)
		}
		i = end
	}
	b.WriteString(text[i:])
	return b.String()
}

func isTokenStop(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '"', '\'', '`', ',', ';', '(', ')', '[', ']', '{', '}', '<', '>', '=', '|', '&', '?', '#':
		return true
	}
	return false
}

// maskValue renders a log value (a panic value, say) as masked text.
func maskValue(mask func(string) string, v any) string {
	return mask(fmt.Sprint(v))
}
