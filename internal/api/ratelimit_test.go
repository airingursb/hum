package api

import (
	"bytes"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Keys of one person, user:dave: three agent sessions, a second key for
// session s1 (15.7 per-round keys) and the person's own key.
var (
	secretS1     = "hum_" + strings.Repeat("H", 42) + "A"
	secretS1b    = "hum_" + strings.Repeat("I", 42) + "A"
	secretS2     = "hum_" + strings.Repeat("J", 42) + "A"
	secretDave   = "hum_" + strings.Repeat("K", 42) + "A"
	secretNoSess = "hum_" + strings.Repeat("L", 42) + "A"
)

func init() {
	rwm := []core.Op{core.OpRead, core.OpWrite, core.OpMerge}
	callers[secretS1] = core.Caller{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1A", Principal: "user:dave", Kind: core.KeySession,
		AgentSession: "s1", Paths: []string{"/hum/"}, Ops: rwm}
	callers[secretS1b] = core.Caller{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0C1B", Principal: "user:dave", Kind: core.KeySession,
		AgentSession: "s1", Paths: []string{"/hum/"}, Ops: rwm}
	callers[secretS2] = core.Caller{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0C2A", Principal: "user:dave", Kind: core.KeySession,
		AgentSession: "s2", Paths: []string{"/hum/"}, Ops: rwm}
	callers[secretDave] = core.Caller{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0C3A", Principal: "user:dave", Kind: core.KeyPerson,
		Paths: []string{"/"}, Ops: rwm}
	callers[secretNoSess] = core.Caller{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0C4A", Principal: "user:dave", Kind: core.KeySession,
		Paths: []string{"/hum/"}, Ops: rwm}
}

// rlHarness is newHarness with rate limiting on.
func rlHarness(t *testing.T, cfg *RateLimitConfig) *harness {
	h := newHarness(t)
	clock := func() time.Time { h.nowMu.Lock(); defer h.nowMu.Unlock(); return h.now }
	h.srv = New(Config{Core: h.core, Idem: h.idem, Version: "0.1.0-test", Now: clock, Logger: quiet, RateLimit: cfg})
	openDraftOK(h)
	return h
}

var draftBody = map[string]any{"title": "t", "paths": []string{"/hum/"}}

func postDraft(h *harness, secret, key string) resp {
	h.t.Helper()
	return h.do("POST", "/api/v1/drafts", secret, key, draftBody)
}

// checkRL asserts the three RateLimit-* headers.
func checkRL(t *testing.T, r resp, limit, remaining, reset int) {
	t.Helper()
	got := [3]string{r.header.Get("RateLimit-Limit"), r.header.Get("RateLimit-Remaining"), r.header.Get("RateLimit-Reset")}
	want := [3]string{strconv.Itoa(limit), strconv.Itoa(remaining), strconv.Itoa(reset)}
	if got != want {
		t.Fatalf("RateLimit-Limit/Remaining/Reset = %v, want %v (status %d %s)", got, want, r.status, r.body)
	}
}

func checkLimited(t *testing.T, r resp, class Class, subject SubjectKind, limit int64, window time.Duration) map[string]any {
	t.Helper()
	e := r.errObj(t, 429, apierr.RateLimited)
	d, _ := e["details"].(map[string]any)
	if d["class"] != string(class) || d["subject"] != string(subject) ||
		d["limit"] != float64(limit) || d["window_seconds"] != window.Seconds() || len(d) != 4 {
		t.Fatalf("details = %v, want %s/%s/%d/%v", d, class, subject, limit, window)
	}
	if e["retryable"] != true {
		t.Fatalf("RATE_LIMITED not retryable: %s", r.body)
	}
	if r.header.Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
	return e
}

func TestDefaultRateLimit(t *testing.T) {
	d := DefaultRateLimit()
	if d.Session != (Limits{WritePerMin: 60, MergePerMin: 10, ReadFilesPerMin: 3000, UploadBytesPerHour: 200_000_000}) ||
		d.PersonFactor != 5 || d.PauseAfter != 10 || d.PauseWindow != time.Hour || d.Pauser != nil || d.Limiter != nil {
		t.Fatalf("DefaultRateLimit = %+v", d)
	}
}

// TestRateLimitOff: without Config.RateLimit nothing is counted or sent.
func TestRateLimitOff(t *testing.T) {
	h := newHarness(t)
	openDraftOK(h)
	for i := 0; i < 100; i++ {
		r := postDraft(h, secretS1, "k"+strconv.Itoa(i))
		if r.status != 201 {
			t.Fatalf("write %d: %d %s", i, r.status, r.body)
		}
		for _, hd := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset", "Retry-After"} {
			if r.header.Get(hd) != "" {
				t.Fatalf("%s sent with rate limiting off", hd)
			}
		}
	}
}

// TestRateLimitWrites: the 61st write of a session in a minute is limited
// before its Idempotency-Key is reserved; after Retry-After the same key
// goes through exactly once.
func TestRateLimitWrites(t *testing.T) {
	h := rlHarness(t, DefaultRateLimit())
	for i := 1; i <= 60; i++ {
		r := postDraft(h, secretS1, "w"+strconv.Itoa(i))
		if r.status != 201 {
			t.Fatalf("write %d: %d %s", i, r.status, r.body)
		}
		if i == 1 {
			checkRL(t, r, 60, 59, 1)
		}
	}
	r := postDraft(h, secretS1, "w61")
	checkLimited(t, r, ClassWrite, SubjectSession, 60, time.Minute)
	checkRL(t, r, 60, 0, 60)
	if got := r.header.Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	if n := h.core.count("OpenDraft"); n != 60 {
		t.Fatalf("OpenDraft ran %d times", n)
	}
	if _, ok := h.idem.Get(ScopeHash("user:dave", "POST", "/api/v1/drafts", "w61")); ok {
		t.Fatal("a limited write reserved its Idempotency-Key")
	}

	h.advance(time.Second)
	r = postDraft(h, secretS1, "w61")
	if r.status != 201 || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("retry after Retry-After: %d %v %s", r.status, r.header, r.body)
	}
	checkRL(t, r, 60, 0, 60)
	h.advance(time.Second)
	r = postDraft(h, secretS1, "w61")
	if r.status != 201 || r.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("second retry: %d %v %s", r.status, r.header, r.body)
	}
	if n := h.core.count("OpenDraft"); n != 61 {
		t.Fatalf("OpenDraft ran %d times, want 61", n)
	}

	// Another session of the same person has its own bucket.
	if r := postDraft(h, secretS2, "other"); r.status != 201 {
		t.Fatalf("other session: %d %s", r.status, r.body)
	}
	// A minute later the bucket is full again.
	h.advance(time.Minute)
	checkRL(t, postDraft(h, secretS1, "later"), 60, 59, 1)
}

// TestRateLimitBatchGet: batchGet counts the files it asks for; other reads
// count one.
func TestRateLimitBatchGet(t *testing.T) {
	cfg := DefaultRateLimit()
	cfg.Session.ReadFilesPerMin = 10
	h := rlHarness(t, cfg)
	h.core.readFiles = func(_ core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		out := core.ReadFilesResult{Version: core.ResolvedVersion{Kind: core.VersionRefHead, Ref: "main", Seq: 7}}
		for _, f := range req.Files {
			out.Files = append(out.Files, core.FileResult{Path: f.Path})
		}
		return out, nil
	}
	files := func(n int) map[string]any {
		fs := make([]map[string]any, n)
		for i := range fs {
			fs[i] = map[string]any{"path": "/hum/f" + strconv.Itoa(i)}
		}
		return map[string]any{"files": fs}
	}
	r := h.do("POST", "/api/v1/files:batchGet", secretS1, "", files(4))
	if r.status != 200 {
		t.Fatalf("batchGet: %d %s", r.status, r.body)
	}
	checkRL(t, r, 10, 6, 24)
	checkRL(t, h.do("POST", "/api/v1/files:batchGet", secretS1, "", files(4)), 10, 2, 48)
	r = h.do("POST", "/api/v1/files:batchGet", secretS1, "", files(3))
	checkLimited(t, r, ClassReadFiles, SubjectSession, 10, time.Minute)
	if got := r.header.Get("Retry-After"); got != "6" { // one file per 6 s
		t.Fatalf("Retry-After = %q", got)
	}
	if n := h.core.count("ReadFiles"); n != 2 {
		t.Fatalf("ReadFiles ran %d times", n)
	}
	r = h.do("GET", "/api/v1/refs", secretS1, "", nil)
	if r.status != 200 {
		t.Fatalf("refs: %d %s", r.status, r.body)
	}
	checkRL(t, r, 10, 1, 54)
}

// TestRateLimitPerson: a person's keys share Session × PersonFactor.
func TestRateLimitPerson(t *testing.T) {
	cfg := DefaultRateLimit()
	cfg.Session.WritePerMin = 4
	cfg.PersonFactor = 2 // person: 8 writes a minute
	h := rlHarness(t, cfg)
	for i := 0; i < 4; i++ {
		if r := postDraft(h, secretS1, "a"+strconv.Itoa(i)); r.status != 201 {
			t.Fatalf("s1 write %d: %d %s", i, r.status, r.body)
		}
	}
	checkLimited(t, postDraft(h, secretS1, "a4"), ClassWrite, SubjectSession, 4, time.Minute)
	for i := 0; i < 4; i++ {
		r := postDraft(h, secretS2, "b"+strconv.Itoa(i))
		if r.status != 201 {
			t.Fatalf("s2 write %d: %d %s", i, r.status, r.body)
		}
		if i == 3 {
			// Both buckets are empty; the session's comes first.
			checkRL(t, r, 4, 0, 60)
		}
	}
	// The person's own key, and a session key without a session id, pay
	// into the same principal bucket.
	checkLimited(t, postDraft(h, secretDave, "c0"), ClassWrite, SubjectPrincipal, 8, time.Minute)
	r := postDraft(h, secretNoSess, "d0")
	checkLimited(t, r, ClassWrite, SubjectPrincipal, 8, time.Minute)
	if strings.Contains(string(r.body), "k_") || strings.Contains(string(r.body), "dave") {
		t.Fatalf("RATE_LIMITED names a key or a principal: %s", r.body)
	}
	// Another person is not affected.
	if r := postDraft(h, secretAdmin, "e0"); r.status != 201 {
		t.Fatalf("other person: %d %s", r.status, r.body)
	}
}

// TestRateLimitDefaultPersonFactor: with the default values two session
// keys reach 120 writes a minute together, under the person's 300.
func TestRateLimitDefaultPersonFactor(t *testing.T) {
	h := rlHarness(t, DefaultRateLimit())
	var last resp
	for _, s := range []string{secretS1, secretS2} {
		for i := 0; i < 60; i++ {
			last = postDraft(h, s, s[4:6]+strconv.Itoa(i))
			if last.status != 201 {
				t.Fatalf("write %d: %d %s", i, last.status, last.body)
			}
		}
	}
	r := postDraft(h, secretDave, "p")
	if r.status != 201 {
		t.Fatalf("person key: %d %s", r.status, r.body)
	}
	checkRL(t, r, 300, 179, 25) // 121 of 300 used, 5 back a second
}

// TestRateLimitMerge: a merge is a write and a merge; a limited merge takes
// neither.
func TestRateLimitMerge(t *testing.T) {
	cfg := DefaultRateLimit()
	cfg.Session.MergePerMin = 1
	h := rlHarness(t, cfg)
	h.core.merge = func(core.Caller, core.MergeRequest) (core.MergeResult, error) {
		return core.MergeResult{Ref: "main", Seq: 9, Attempts: 1}, nil
	}
	target := "/api/v1/drafts/" + draftID + "/merge"
	r := h.do("POST", target, secretS1, "m1", map[string]any{"rev": 1})
	if r.status != 200 {
		t.Fatalf("merge: %d %s", r.status, r.body)
	}
	checkRL(t, r, 1, 0, 60) // the merge bucket is the tightest
	checkLimited(t, h.do("POST", target, secretS1, "m2", map[string]any{"rev": 1}), ClassMerge, SubjectSession, 1, time.Minute)
	checkRL(t, postDraft(h, secretS1, "w"), 60, 58, 2)
}

// TestRateLimitUpload: uploads count Content-Length against an hourly
// byte budget.
func TestRateLimitUpload(t *testing.T) {
	cfg := DefaultRateLimit()
	cfg.Session.UploadBytesPerHour = 100
	h := rlHarness(t, cfg)
	h.core.upload = func(_ core.Caller, _ string, sha core.Hash, size int64, body io.Reader) (core.UploadResult, error) {
		_, _ = io.Copy(io.Discard, body)
		return core.UploadResult{UploadID: "u_1", SHA256: sha, Size: size}, nil
	}
	target := "/api/v1/drafts/" + draftID + "/uploads/sha256:" + strings.Repeat("ab", 32)
	r := h.do("PUT", target, secretS1, "", strings.Repeat("x", 60))
	if r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	checkRL(t, r, 100, 40, 2160)
	r = h.do("PUT", target, secretS1, "", strings.Repeat("x", 60))
	checkLimited(t, r, ClassUploadBytes, SubjectSession, 100, time.Hour)
	if got := r.header.Get("Retry-After"); got != "720" {
		t.Fatalf("Retry-After = %q", got)
	}
}

// TestRateLimitFree: /whoami, /healthz and /readyz cost nothing and carry no
// headers; failed authentication is not counted either.
func TestRateLimitFree(t *testing.T) {
	cfg := DefaultRateLimit()
	cfg.Session.ReadFilesPerMin = 1
	h := rlHarness(t, cfg)
	if r := h.do("GET", "/api/v1/refs", secretS1, "", nil); r.status != 200 {
		t.Fatal(r.status)
	}
	h.do("GET", "/api/v1/refs", secretS1, "", nil).errObj(t, 429, apierr.RateLimited)
	for _, p := range []string{"/api/v1/whoami", "/healthz", "/readyz"} {
		r := h.do("GET", p, secretS1, "", nil)
		if r.status != 200 || r.header.Get("RateLimit-Limit") != "" {
			t.Fatalf("%s: %d %v", p, r.status, r.header)
		}
	}
	r := h.do("GET", "/api/v1/refs", secretUnknown, "", nil)
	r.errObj(t, 401, apierr.Unauthenticated)
	if r.header.Get("RateLimit-Limit") != "" {
		t.Fatal("headers on an unauthenticated request")
	}
}

// TestRateLimitServiceKey: service keys have their own bucket.
func TestRateLimitServiceKey(t *testing.T) {
	cfg := DefaultRateLimit()
	cfg.Service.ReadFilesPerMin = 7
	h := rlHarness(t, cfg)
	r := h.do("GET", "/api/v1/keys", secretNoRead, "", nil)
	if r.status != 200 {
		t.Fatalf("list keys: %d %s", r.status, r.body)
	}
	checkRL(t, r, 7, 6, 9)
}

// TestRateLimitPause: after PauseAfter limits within the window the
// session's writes answer SESSION_PAUSED, for every key of that session;
// reads go on, and other sessions are not touched.
func TestRateLimitPause(t *testing.T) {
	pauser := NewMemPauser()
	cfg := DefaultRateLimit()
	cfg.Session.WritePerMin = 1
	cfg.PauseAfter = 3
	cfg.Pauser = pauser
	h := rlHarness(t, cfg)

	if r := postDraft(h, secretS1, "ok"); r.status != 201 {
		t.Fatal(r.status, string(r.body))
	}
	for i := 0; i < 3; i++ {
		if i == 2 && len(pauser.Paused()) != 0 {
			t.Fatal("paused before the third limit")
		}
		checkLimited(t, postDraft(h, secretS1, "x"+strconv.Itoa(i)), ClassWrite, SubjectSession, 1, time.Minute)
	}
	ps := pauser.Paused()
	if len(ps) != 1 {
		t.Fatalf("pauses = %+v", ps)
	}
	want := Pause{Subject: Subject{SubjectSession, "user:dave/s1"}, KeyID: callers[secretS1].KeyID, Principal: "user:dave",
		AgentSession: "s1", Reason: "rate_limited", Class: ClassWrite, Count: 3, PausedAt: t0}
	if ps[0] != want {
		t.Fatalf("pause = %+v, want %+v", ps[0], want)
	}

	h.advance(time.Minute) // tokens back; the pause stays
	before := h.core.count("OpenDraft")
	for _, s := range []string{secretS1, secretS1b} {
		r := postDraft(h, s, "paused")
		e := r.errObj(t, 429, apierr.SessionPaused)
		d, _ := e["details"].(map[string]any)
		if d["key_id"] != callers[secretS1].KeyID || d["agent_session"] != "s1" || d["reason"] != "rate_limited" ||
			d["paused_at"] != "2026-12-19T10:00:00Z" {
			t.Fatalf("details = %v", d)
		}
		next, _ := e["next"].([]any)
		if len(next) != 1 || !strings.HasPrefix(next[0].(string), "hum key resume "+callers[secretS1].KeyID) {
			t.Fatalf("next = %v", e["next"])
		}
		if e["retryable"] != false || r.header.Get("Retry-After") != "" || r.header.Get("RateLimit-Limit") != "" {
			t.Fatalf("SESSION_PAUSED: retryable %v, headers %v", e["retryable"], r.header)
		}
		if _, ok := h.idem.Get(ScopeHash("user:dave", "POST", "/api/v1/drafts", "paused")); ok {
			t.Fatal("a paused write reserved its Idempotency-Key")
		}
	}
	// Uploads and merges are writes too.
	h.do("POST", "/api/v1/drafts/"+draftID+"/merge", secretS1, "m", map[string]any{"rev": 1}).errObj(t, 429, apierr.SessionPaused)
	h.do("PUT", "/api/v1/drafts/"+draftID+"/uploads/sha256:"+strings.Repeat("ab", 32), secretS1, "", "x").errObj(t, 429, apierr.SessionPaused)
	if n := h.core.count("OpenDraft") - before; n != 0 {
		t.Fatalf("core ran %d paused writes", n)
	}
	if r := h.do("GET", "/api/v1/refs", secretS1, "", nil); r.status != 200 {
		t.Fatalf("read while paused: %d %s", r.status, r.body)
	}
	if r := postDraft(h, secretS2, "s2"); r.status != 201 {
		t.Fatalf("other session: %d %s", r.status, r.body)
	}

	if !pauser.Resume(want.Subject) {
		t.Fatal("Resume found no pause")
	}
	if r := postDraft(h, secretS1, "paused"); r.status != 201 {
		t.Fatalf("write after resume: %d %s", r.status, r.body)
	}
}

// TestRateLimitPauseWindow: limits spread over more than the window do not
// pause; keys without a session are paused by key.
func TestRateLimitPauseWindow(t *testing.T) {
	pauser := NewMemPauser()
	cfg := DefaultRateLimit()
	cfg.Session.WritePerMin = 1
	cfg.PauseAfter = 2
	cfg.Pauser = pauser
	h := rlHarness(t, cfg)
	postDraft(h, secretNoSess, "a")
	postDraft(h, secretNoSess, "b").errObj(t, 429, apierr.RateLimited)
	h.advance(time.Hour)
	postDraft(h, secretNoSess, "c")
	postDraft(h, secretNoSess, "d").errObj(t, 429, apierr.RateLimited)
	if n := len(pauser.Paused()); n != 0 {
		t.Fatalf("%d pauses for limits an hour apart", n)
	}
	postDraft(h, secretNoSess, "e").errObj(t, 429, apierr.RateLimited)
	ps := pauser.Paused()
	if len(ps) != 1 || ps[0].Subject != (Subject{SubjectKey, callers[secretNoSess].KeyID}) || ps[0].Count != 2 {
		t.Fatalf("pauses = %+v", ps)
	}
	postDraft(h, secretNoSess, "f").errObj(t, 429, apierr.SessionPaused)
}

// TestRateLimitPersonDenialNoPause: person bucket denial does not count
// toward pause. A session limited only because its person's bucket is
// empty is not paused, and person and service keys are never paused.
func TestRateLimitPersonDenialNoPause(t *testing.T) {
	pauser := NewMemPauser()
	cfg := DefaultRateLimit()
	cfg.Session.WritePerMin = 4
	cfg.PersonFactor = 1 // person: 4 writes a minute, all sessions together
	cfg.Service.ReadFilesPerMin = 1
	cfg.PauseAfter = 2
	cfg.Pauser = pauser
	h := rlHarness(t, cfg)
	for i := 0; i < 4; i++ {
		if r := postDraft(h, secretS2, "s2-"+strconv.Itoa(i)); r.status != 201 {
			t.Fatalf("s2 write %d: %d %s", i, r.status, r.body)
		}
	}
	if r := h.do("GET", "/api/v1/keys", secretNoRead, "", nil); r.status != 200 {
		t.Fatalf("service key: %d %s", r.status, r.body)
	}
	// s1 has its own 4 left, but the person has none.
	for i := 0; i < 5; i++ {
		checkLimited(t, postDraft(h, secretS1, "s1-"+strconv.Itoa(i)), ClassWrite, SubjectPrincipal, 4, time.Minute)
		checkLimited(t, postDraft(h, secretDave, "p-"+strconv.Itoa(i)), ClassWrite, SubjectPrincipal, 4, time.Minute)
		checkLimited(t, h.do("GET", "/api/v1/keys", secretNoRead, "", nil), ClassReadFiles, SubjectKey, 1, time.Minute)
	}
	if ps := pauser.Paused(); len(ps) != 0 {
		t.Fatalf("pauses = %+v", ps)
	}
	h.advance(time.Minute)
	for _, s := range []string{secretS1, secretDave} {
		if r := postDraft(h, s, "after"+s[4:6]); r.status != 201 {
			t.Fatalf("write after refill: %d %s", r.status, r.body)
		}
	}
}

// readCounter counts the bytes a handler reads from a request body.
type readCounter struct {
	r io.Reader
	n int
}

func (c *readCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// TestRateLimitBeforeBody: a limited or paused write is answered before
// its body is read; batchGet reads its body first to count the files.
func TestRateLimitBeforeBody(t *testing.T) {
	pauser := NewMemPauser()
	cfg := DefaultRateLimit()
	cfg.Session.WritePerMin = 1
	cfg.PauseAfter = 2
	cfg.Pauser = pauser
	h := rlHarness(t, cfg)
	send := func(method, target, key string, body []byte) (resp, int) {
		t.Helper()
		rc := &readCounter{r: bytes.NewReader(body)}
		req := httptest.NewRequest(method, target, rc)
		req.Header.Set("Authorization", "Bearer "+secretS1)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rec, req)
		return resp{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}, rc.n
	}
	big := bytes.Repeat([]byte(" "), 1<<20)
	draft := append([]byte(`{"title":"t","paths":["/hum/"]}`), big...)
	if r, n := send("POST", "/api/v1/drafts", "a", draft); r.status != 201 || n != len(draft) {
		t.Fatalf("first write: %d, read %d of %d bytes: %s", r.status, n, len(draft), r.body)
	}
	r, n := send("POST", "/api/v1/drafts", "b", draft)
	checkLimited(t, r, ClassWrite, SubjectSession, 1, time.Minute)
	if n != 0 {
		t.Fatalf("a limited write read %d body bytes", n)
	}
	send("POST", "/api/v1/drafts", "c", draft) // second limit: paused
	h.advance(time.Minute)
	r, n = send("POST", "/api/v1/drafts", "d", draft)
	r.errObj(t, 429, apierr.SessionPaused)
	if n != 0 {
		t.Fatalf("a paused write read %d body bytes", n)
	}

	cfg = DefaultRateLimit()
	cfg.Session.ReadFilesPerMin = 2
	h = rlHarness(t, cfg)
	h.core.readFiles = func(_ core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		return core.ReadFilesResult{Version: core.ResolvedVersion{Kind: core.VersionRefHead, Ref: "main", Seq: 7}}, nil
	}
	if r := h.do("GET", "/api/v1/refs", secretS1, "", nil); r.status != 200 {
		t.Fatalf("refs: %d %s", r.status, r.body)
	}
	three := []byte(`{"files":[{"path":"/hum/a"},{"path":"/hum/b"},{"path":"/hum/c"}]}`)
	r, n = send("POST", "/api/v1/files:batchGet", "", three)
	checkLimited(t, r, ClassReadFiles, SubjectSession, 2, time.Minute)
	if n != len(three) {
		t.Fatalf("batchGet read %d of %d body bytes", n, len(three))
	}
}

// TestRateLimitEmptyUpload: an upload with no bytes to count costs one
// write, so empty uploads are not free; a duplicate upload of content the
// draft already has is charged like a new one.
func TestRateLimitEmptyUpload(t *testing.T) {
	cfg := DefaultRateLimit()
	cfg.Session.WritePerMin = 2
	cfg.Session.UploadBytesPerHour = 100
	h := rlHarness(t, cfg)
	staged := false
	h.core.upload = func(_ core.Caller, _ string, sha core.Hash, size int64, body io.Reader) (core.UploadResult, error) {
		_, _ = io.Copy(io.Discard, body)
		res := core.UploadResult{UploadID: "u_1", SHA256: sha, Size: size, AlreadyStaged: staged}
		staged = true
		return res, nil
	}
	empty := "/api/v1/drafts/" + draftID + "/uploads/sha256:" + strings.Repeat("e3", 32)
	r := h.do("PUT", empty, secretS1, "", "")
	if r.status != 201 {
		t.Fatalf("empty upload: %d %s", r.status, r.body)
	}
	checkRL(t, r, 2, 1, 30)
	if r := h.do("PUT", empty, secretS1, "", ""); r.status != 200 {
		t.Fatalf("empty upload again: %d %s", r.status, r.body)
	}
	checkLimited(t, h.do("PUT", empty, secretS1, "", ""), ClassWrite, SubjectSession, 2, time.Minute)

	full := "/api/v1/drafts/" + draftID + "/uploads/sha256:" + strings.Repeat("ab", 32)
	staged = false
	checkRL(t, h.do("PUT", full, secretS1, "", strings.Repeat("x", 30)), 100, 70, 1080)
	r = h.do("PUT", full, secretS1, "", strings.Repeat("x", 30))
	if r.status != 200 {
		t.Fatalf("duplicate upload: %d %s", r.status, r.body)
	}
	checkRL(t, r, 100, 40, 2160)
}

// TestRateLimitConcurrentWrites: concurrent writes of one session through
// the server get exactly the session's budget; the rest are limited, and
// the pause count is kept consistent (run under -race).
func TestRateLimitConcurrentWrites(t *testing.T) {
	pauser := NewMemPauser()
	cfg := DefaultRateLimit()
	cfg.Session.WritePerMin = 20
	cfg.PauseAfter = 1000
	cfg.Pauser = pauser
	h := rlHarness(t, cfg)
	var wg sync.WaitGroup
	var mu sync.Mutex
	status := map[int]int{}
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				r := postDraft(h, secretS1, "c"+strconv.Itoa(g)+"-"+strconv.Itoa(i))
				mu.Lock()
				status[r.status]++
				mu.Unlock()
			}
		}(g)
	}
	wg.Wait()
	if status[201] != 20 || status[429] != 60 || len(status) != 2 {
		t.Fatalf("statuses = %v, want 20 × 201 and 60 × 429", status)
	}
	if n := h.core.count("OpenDraft"); n != 20 {
		t.Fatalf("OpenDraft ran %d times", n)
	}
	if len(pauser.Paused()) != 0 {
		t.Fatal("paused below PauseAfter")
	}
}

// TestRateLimitLongPoll: GET /events?wait= is charged one read when it
// starts, however long it waits.
func TestRateLimitLongPoll(t *testing.T) {
	h, ff := newFeatureHarness(t)
	cfg := DefaultRateLimit()
	cfg.Session.ReadFilesPerMin = 2 // one back every 30 s
	h.srv = New(Config{Core: h.core, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: quiet,
		Events: ff, Webhooks: ff, Jobs: ff, RateLimit: cfg})
	ff.listEvents = func(_ core.Caller, q EventQuery) (EventPage, error) {
		h.advance(q.Wait) // the poll waits its full time and finds nothing
		return EventPage{}, nil
	}
	for i := 0; i < 3; i++ {
		r := h.do("GET", "/api/v1/events?wait=30", secretS1, "", nil)
		if r.status != 200 {
			t.Fatalf("poll %d: %d %s", i, r.status, r.body)
		}
		// 2 - 1 at the start of every poll; the 30 s waited refill the one.
		checkRL(t, r, 2, 1, 30)
	}
	if n := h.core.count("ListEvents"); n != 3 {
		t.Fatalf("ListEvents ran %d times", n)
	}
	// Polls that return at once use the bucket up on the third.
	ff.listEvents = func(core.Caller, EventQuery) (EventPage, error) { return EventPage{}, nil }
	for i := 0; i < 2; i++ {
		if r := h.do("GET", "/api/v1/events?wait=30", secretS1, "", nil); r.status != 200 {
			t.Fatalf("quick poll %d: %d %s", i, r.status, r.body)
		}
	}
	checkLimited(t, h.do("GET", "/api/v1/events?wait=30", secretS1, "", nil), ClassReadFiles, SubjectSession, 2, time.Minute)
	if n := h.core.count("ListEvents"); n != 5 {
		t.Fatalf("ListEvents ran %d times, want 5", n)
	}
}

// TestRateLimitCommit: POST /commit costs one write and one merge (#92,
// D45), like POST /drafts/{id}/merge.
func TestRateLimitCommit(t *testing.T) {
	cfg := DefaultRateLimit()
	cfg.Session.MergePerMin = 1
	h := rlHarness(t, cfg)
	h.core.commit = func(core.Caller, core.CommitRequest) (core.CommitResult, error) {
		return core.CommitResult{MergeResult: core.MergeResult{Ref: "main", Seq: 9, Attempts: 1}, DraftID: draftID}, nil
	}
	body := map[string]any{"message": "m", "changes": []map[string]any{{"path": "/hum/a.md", "op": "add", "content_b64": "YQo="}}}
	r := h.do("POST", "/api/v1/commit", secretS1, "c1", body)
	if r.status != 200 {
		t.Fatalf("commit: %d %s", r.status, r.body)
	}
	checkRL(t, r, 1, 0, 60) // the merge bucket is the tightest
	checkLimited(t, h.do("POST", "/api/v1/commit", secretS1, "c2", body), ClassMerge, SubjectSession, 1, time.Minute)
	checkRL(t, postDraft(h, secretS1, "w"), 60, 58, 2)
	if n := h.core.count("Commit"); n != 1 {
		t.Fatalf("core called %d times", n)
	}
}
