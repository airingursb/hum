package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// Masking concealed paths in humd's own log (13.4 遮蔽, last item).
//
// humd's run log must not carry the name of a path whose level is concealed
// (conceal: true in the level config): such a path is written as
// "[masked:<level name>:<first 16 hex of HMAC-SHA256(key, path)>]" instead,
// so the same path gives the same token on every line of one key. Paths on
// other levels are logged as they are. The audit log (13.6) keeps the
// original path; only admins read it.
//
// Why HMAC and not a plain hash: design 13.4 only asks that the log carry a
// hash ("只记哈希"). Concealed directory names are few and guessable (a team
// name, a quarter, "hr/"), so a plain sha256 of them can be reversed by
// hashing a dictionary of candidates. A keyed hash cannot be checked without
// the key. This is stricter than 13.4 and waits for Airing's confirmation
// (core / design owner).
//
// The key is Config.LogMaskKey. humd is meant to derive it from
// HUM_MASTER_KEY like its other keys (cmd/humd/config.go subKey, e.g.
// subKey(master, "log-mask")); that wiring is in cmd/humd and not done here.
// Without a key, New draws a random one: tokens are stable within one process
// and cannot be linked across restarts or instances (and cannot be looked up
// afterwards). An operator who holds the key and wants to know whether a
// token is a given path calls MaskPath(key, path); a small tool around it is
// enough (no CLI command is added, cmd/hum is not this package's).
//
// What is masked: every log line of this package that can carry a path,
// i.e. the 5xx line (message and internal cause), the panic line (URL path
// and panic value) and the idempotency settle line; MaskError does the same
// for a caller outside a request. A path is recognised two ways:
//
//  1. every query value and every JSON string of the request body that
//     starts with "/" is replaced whole, also in its URL-escaped forms, so a
//     name with spaces or commas from the request is masked as one;
//  2. every "/"-led run of the text (maskTokens). Relative paths (no leading
//     "/") are not recognised: core and the API only use absolute paths.
//
// Each candidate's level comes from the current policy
// (core.PolicySnapshot.LevelOf). When the policy cannot be read and no
// earlier one was seen, every candidate is masked as level "unknown": a
// failed policy read is exactly when 5xx are logged, and guessing open would
// log the names the rule protects.
//
// Not covered: humd's background loops log core errors themselves, outside
// this package (cmd/humd/serve.go: "background job stopped" in runServer's
// goJob, "expire drafts failed" in expireLoop, "reclassify step failed" in
// reclassifyLoop). Their "err" values should go through Server.MaskError;
// that change belongs to cmd/humd (Airing).

// policyReader is core.PolicyReader's Policy. The api Core interface does not
// require it, so test fakes need not implement it; humd's core does.
type policyReader interface {
	Policy(ctx context.Context) (core.PolicySnapshot, error)
}

// policyLookupTimeout bounds the policy read of one log line. It is short:
// the line is written on the way out of a failing request, often while PG is
// the thing failing.
const policyLookupTimeout = 200 * time.Millisecond

// policyCacheTTL: a policy read for masking within this long is reused
// without reading again. A read that fails or times out falls back to the
// last policy read, however old.
const policyCacheTTL = time.Second

// maskedPathLen is how many hex digits of the path's HMAC are logged.
const maskedPathLen = 16

// cachedPolicy is the last policy read for masking and when it was read.
type cachedPolicy struct {
	snap core.PolicySnapshot
	at   time.Time
}

// MaskPath is the hex part of the log token of path under key: the first 16
// hex digits of HMAC-SHA256(key, path), a directory taken without its
// trailing slash. A log token "[masked:restricted:<hex>]" is path when
// MaskPath(key, path) == <hex>, key being the Config.LogMaskKey the logging
// humd ran with. It is exported for an operator's lookup tool; humd itself
// does not call it from outside this package.
func MaskPath(key []byte, path string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(hashForm(path)))
	return hex.EncodeToString(m.Sum(nil))[:maskedPathLen]
}

// maskedPath is the log token of a concealed path.
func (s *Server) maskedPath(path, levelName string) string {
	if s.maskKeyRandom {
		s.maskKeyWarn.Do(func() {
			s.log.Warn("log mask key not set: concealed paths in this log are keyed per process and cannot be looked up after a restart")
		})
	}
	return "[masked:" + levelName + ":" + MaskPath(s.maskKey, path) + "]"
}

// newLogMaskKey is the per-process key used when Config.LogMaskKey is empty.
func newLogMaskKey() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic("api.New: cannot draw a log mask key: " + err.Error())
	}
	return k
}

// hashForm is the form of a path that is hashed: a directory is hashed
// without its trailing slash, so "/r/d" and "/r/d/" give the same token.
func hashForm(p string) string {
	if len(p) > 1 {
		return strings.TrimSuffix(p, "/")
	}
	return p
}

// MaskError renders err for humd's log with concealed paths masked, like the
// 5xx line of a request: for log lines written outside a request (humd's
// background loops). nil gives "".
func (s *Server) MaskError(err error) string {
	if err == nil {
		return ""
	}
	return s.newLogMask(nil).masker()(err.Error())
}

// logMask masks the paths of one request in log text. A nil *logMask masks
// nothing; copies of errorContext share one.
type logMask struct {
	s    *Server
	r    *http.Request // nil outside a request
	body []byte        // set once the handler read it
}

// newLogMask returns the mask for request r (nil r: no request values).
func (s *Server) newLogMask(r *http.Request) *logMask { return &logMask{s: s, r: r} }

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
		tok := m.s.maskedPath(p, name)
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
		return maskTokens(text, levelName, m.s.maskedPath)
	}
}

// policySnapshot reads the current policy for a log line. A policy read
// less than policyCacheTTL ago is used as is; otherwise it is read with
// policyLookupTimeout, and a failed or timed-out read falls back to the last
// one read. nil: none is available.
func (s *Server) policySnapshot(r *http.Request) core.PolicySnapshot {
	pr, ok := s.core.(policyReader)
	if !ok {
		return nil
	}
	last := s.lastPolicy.Load()
	if last != nil && time.Since(last.at) < s.policyTTL {
		return last.snap
	}
	ctx := context.Background()
	if r != nil {
		ctx = context.WithoutCancel(r.Context())
	}
	ctx, cancel := context.WithTimeout(ctx, s.policyTimeout)
	defer cancel()
	snap, err := pr.Policy(ctx)
	if err == nil && snap != nil {
		s.lastPolicy.Store(&cachedPolicy{snap: snap, at: time.Now()})
		return snap
	}
	if last != nil {
		return last.snap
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

// maskTokens replaces each "/"-led part of text that names a concealed
// path.
//
// A run (runEndAt) ends at a hard stop (quotes, a backslash as in a JSON
// escape \", ";", brackets, a line break, ": " as in Go's wrapped errors)
// and where the next path starts (" /", ",/"). tok is the run up to its
// first space or comma. A path is concealed when tok, the run, or a
// "/"-ended prefix of the run is (concealedRun), or when a longer prefix is:
// a directory's name may hold a hard-stop character or a space
// ("/hum/R&D/", "/hum/salary (2026)/"; pgcore refuses only a backslash and
// control characters in a path), so concealedPrefix looks past the run's
// end, to where the next path starts.
//
// A concealed path is masked as one token through to maskEnd: the next
// double quote, backslash, line break, ": ", " /" or ",/". A name below a
// concealed directory may hold anything else, so the prose after it on the
// same part is masked with it (fail closed). Otherwise only tok is passed
// through and the scan goes on after it. Trailing punctuation (".,:;!") is
// not part of a path.
//
// Each text costs at most maxMaskLookups policy lookups. Past that, every
// further path counts as concealed under "unknown" (fail closed), so a long
// line of paths costs time in proportion to its length.
func maskTokens(text string, levelName func(string) (string, bool), token func(path, level string) string) string {
	lookups := 0
	look := func(p string) (string, bool) {
		if lookups >= maxMaskLookups {
			return "unknown", true
		}
		lookups++
		return levelName(p)
	}
	var b strings.Builder
	i := 0
	for i < len(text) {
		j := strings.IndexByte(text[i:], '/')
		if j < 0 {
			break
		}
		start := i + j
		runEnd := runEndAt(text, start)
		run := trimPathEnd(text[start:runEnd])
		tokEnd := start
		for tokEnd < len(text) && tokEnd < runEnd && !isSoftStop(text[tokEnd]) {
			tokEnd++
		}
		tok := trimPathEnd(text[start:tokEnd])
		if tok == "/" || tok == "" {
			b.WriteString(text[i:tokEnd])
			i = tokEnd
			continue
		}
		b.WriteString(text[i:start])
		name, ok := concealedRun(tok, run, look)
		hitEnd := start
		if !ok {
			hitEnd, name, ok = concealedPrefix(text, start, look)
		}
		if ok {
			masked := trimPathEnd(text[start:maskEnd(text, hitEnd)])
			b.WriteString(token(masked, name))
			i = start + len(masked)
			continue
		}
		b.WriteString(tok)
		i = start + len(tok)
	}
	b.WriteString(text[i:])
	return b.String()
}

// maxMaskLookups bounds the policy lookups maskTokens makes for one text.
const maxMaskLookups = 4096

// concealedRun says whether tok, run or a "/"-ended prefix of run longer
// than tok is concealed, and under which level name.
func concealedRun(tok, run string, levelName func(string) (string, bool)) (string, bool) {
	if name, ok := levelName(tok); ok {
		return name, true
	}
	if run == tok {
		return "", false
	}
	for k := len(tok); k < len(run); k++ {
		if run[k] == '/' {
			if name, ok := levelName(run[:k+1]); ok {
				return name, true
			}
		}
	}
	return levelName(run)
}

// maxPrefixScan bounds how far concealedPrefix looks ahead from a "/".
const maxPrefixScan = 4096

// concealedPrefix looks for a concealed prefix of the text from start,
// past the characters a run stops at, up to scanEnd (where the next path
// starts). It looks up every "/"-ended prefix (a policy rule's prefix
// always ends with "/"), and the text before each space, ": " and scanEnd
// as a directory named without its slash (levelName adds it). It returns
// where the concealed prefix ends.
func concealedPrefix(text string, start int, levelName func(string) (string, bool)) (int, string, bool) {
	end := scanEnd(text, start)
	for k := start + 1; k <= end; k++ {
		switch {
		case k < end && text[k] == '/':
			if name, ok := lookEscaped(text[start:k+1], levelName); ok {
				return k + 1, name, true
			}
		case k == end || text[k] == ' ' || (text[k] == ':' && k+1 < len(text) && text[k+1] == ' '):
			if p := trimPathEnd(text[start:k]); len(p) > 1 && !strings.HasSuffix(p, "/") {
				if name, ok := lookEscaped(p, levelName); ok {
					return k, name, true
				}
			}
		}
	}
	return 0, "", false
}

// lookEscaped looks p up. A path holds no backslash, so p with one is part
// of a quoted Go string (%q writes a double quote as \" and a full-width
// space as \u3000): it is unquoted first, and not looked up when it does
// not unquote.
func lookEscaped(p string, levelName func(string) (string, bool)) (string, bool) {
	if !strings.Contains(p, "\\") {
		return levelName(p)
	}
	u, err := strconv.Unquote(`"` + p + `"`)
	if err != nil || strings.Contains(u, "\\") {
		return "", false
	}
	return levelName(u)
}

// scanEnd is where concealedPrefix stops looking: where the next path
// starts (" /", ",/", or \"/ as a quoted string inside a JSON string
// starts), a line break, a URL's "://", or maxPrefixScan bytes on. It goes
// on past other escapes: a quoted name may hold \" or \u3000.
func scanEnd(text string, start int) int {
	limit := min(len(text), start+maxPrefixScan)
	for k := start + 1; k < limit; k++ {
		switch c := text[k]; {
		case c == '\n' || c == '\r':
			return k
		case c == '\\' && strings.HasPrefix(text[k:], `\"/`):
			return k
		case (c == ' ' || c == ',') && k+1 < len(text) && text[k+1] == '/':
			return k
		case c == ':' && strings.HasPrefix(text[k:], "://"):
			return k
		}
	}
	return limit
}

// maskEnd is where a concealed path whose matched part ends at from is
// masked to: a closing quote, a line break, ": " (a wrapped Go error's
// part), " /" or ",/" (the next path). A quote, bare or escaped (\"),
// closes when ",", ":", "}", "]" or the end follows it; otherwise it is part
// of the name, as other escapes (\u3000) are. It does not stop at a hard
// stop or a space: a name below a concealed directory may hold one (fail
// closed).
func maskEnd(text string, from int) int {
	for e := from; e < len(text); e++ {
		switch c := text[e]; c {
		case '\n', '\r':
			return e
		case '"':
			if closesQuote(text, e+1) {
				return e
			}
		case '\\':
			if e+1 < len(text) && text[e+1] == '"' && closesQuote(text, e+2) {
				return e
			}
			e++ // the escaped byte is part of the name
		case ':':
			if e+1 < len(text) && text[e+1] == ' ' {
				return e
			}
		case ' ', ',':
			if e+1 < len(text) && text[e+1] == '/' {
				return e
			}
		}
	}
	return len(text)
}

// closesQuote says whether a quote whose next byte is at i closes a quoted
// string: the end, or ",", ":", "}" or "]" follows it.
func closesQuote(text string, i int) bool {
	return i >= len(text) || strings.IndexByte(",:}]", text[i]) >= 0
}

// runEndAt is where the "/"-led run starting at start ends.
func runEndAt(text string, start int) int {
	end := start
	for end < len(text) {
		c := text[end]
		if isHardStop(c) {
			break
		}
		if end+1 < len(text) {
			next := text[end+1]
			// ": " ends a wrapped Go error's part; " /" and ",/" start
			// the next path; "://" is a URL's, not a path's (its "//"
			// would put every prefix after it at the highest level).
			if c == ':' && (next == ' ' || strings.HasPrefix(text[end:], "://")) {
				break
			}
			if (c == ' ' || c == ',') && next == '/' {
				break
			}
		}
		end++
	}
	return end
}

// trimPathEnd drops trailing punctuation and spaces, which are not part of
// a path.
func trimPathEnd(s string) string { return strings.TrimRight(s, ".,:;! ") }

func isSoftStop(c byte) bool { return c == ' ' || c == ',' }

func isHardStop(c byte) bool {
	switch c {
	case '\t', '\n', '\r', '"', '\'', '`', '\\', ';', '(', ')', '[', ']', '{', '}', '<', '>', '=', '|', '&', '?', '#':
		return true
	}
	return false
}

// maskValue renders a log value (a panic value, say) as masked text.
func maskValue(mask func(string) string, v any) string {
	return mask(fmt.Sprint(v))
}
