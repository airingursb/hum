package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Limits are the rates of one kind of subject (9.8 table).
type Limits struct {
	WritePerMin        int64
	MergePerMin        int64
	ReadFilesPerMin    int64
	UploadBytesPerHour int64
}

func (l Limits) rate(c Class) Rate {
	switch c {
	case ClassWrite:
		return Rate{l.WritePerMin, time.Minute}
	case ClassMerge:
		return Rate{l.MergePerMin, time.Minute}
	case ClassReadFiles:
		return Rate{l.ReadFilesPerMin, time.Minute}
	case ClassUploadBytes:
		return Rate{l.UploadBytesPerHour, time.Hour}
	}
	return Rate{}
}

// Times multiplies every rate by f.
func (l Limits) Times(f int64) Limits {
	return Limits{l.WritePerMin * f, l.MergePerMin * f, l.ReadFilesPerMin * f, l.UploadBytesPerHour * f}
}

// RateLimitConfig turns rate limiting on (Config.RateLimit). Start from
// DefaultRateLimit. humd is meant to fill it from HUM_RATELIMIT_* (issue
// #83); that wiring is cmd/humd's.
type RateLimitConfig struct {
	// Session is the rate of one agent session (a session key, or every
	// session key with the same principal and agent_session).
	Session Limits
	// PersonFactor sizes the principal bucket, shared by a person key and
	// all session keys of that principal: Session × PersonFactor. 0 means 1.
	PersonFactor int64
	// Service is the rate of each service key. Per-key overrides need
	// access_keys.rate_limits (contract PR), not built yet.
	Service Limits

	// PauseAfter pauses a session's writes once it was limited this many
	// times within PauseWindow. 0 (or a nil Pauser) never pauses.
	PauseAfter  int
	PauseWindow time.Duration // 0 means one hour
	Pauser      Pauser

	// Limiter keeps the buckets; nil means NewMemLimiter on Config.Now.
	Limiter Limiter
}

// MB is 10^6 bytes, as 9.8 writes "200 MB".
const MB = 1000 * 1000

// DefaultRateLimit returns the initial values of 9.8 and issue #83: per
// session 60 writes, 10 merges and 3,000 files read a minute and 200 MB of
// uploads an hour; a person 5 times that; pause after 10 limits in an hour.
// The merge rate and the service default (assumed: the same as a person)
// are not decided yet. Pauser is left nil, so nothing pauses until humd
// passes the core-backed one.
func DefaultRateLimit() *RateLimitConfig {
	session := Limits{WritePerMin: 60, MergePerMin: 10, ReadFilesPerMin: 3000, UploadBytesPerHour: 200 * MB}
	return &RateLimitConfig{
		Session:      session,
		PersonFactor: 5,
		Service:      session.Times(5),
		PauseAfter:   10,
		PauseWindow:  time.Hour,
	}
}

// Pause is one paused subject.
type Pause struct {
	Subject      Subject
	KeyID        string // the key whose request tipped it over
	Principal    string
	AgentSession string
	Reason       string
	Class        Class // the class of the last limit
	Count        int   // limits within the window
	PausedAt     time.Time
}

// Pauser records and reads write pauses (9.8). The core-backed one
// (core.Keys.PauseWrites, Caller.WritesPausedAt) needs the contract PR of
// issue #83; MemPauser serves tests and a single process.
type Pauser interface {
	// PauseWrites pauses p.Subject's writes.
	PauseWrites(ctx context.Context, p Pause) error
	// WritesPaused returns the pause that covers c's writes, or nil.
	WritesPaused(ctx context.Context, c core.Caller) (*Pause, error)
}

// PauseSubject is the subject a pause is kept under: the agent session for
// session keys that carry one (so a new key for the same session is paused
// too, 15.7), else the key. It is also the session key's own bucket. Only
// session keys are ever paused (9.8 pauses sessions); person and service
// keys have no resume route and are only limited.
func PauseSubject(c core.Caller) Subject {
	if c.Kind == core.KeySession && c.AgentSession != "" {
		return Subject{SubjectSession, c.Principal + "/" + c.AgentSession}
	}
	return Subject{SubjectKey, c.KeyID}
}

// pausable reports whether c's writes can be paused: session keys only.
func pausable(c core.Caller) bool { return c.Kind == core.KeySession }

// MemPauser is an in-memory Pauser.
type MemPauser struct {
	mu     sync.Mutex
	paused map[Subject]Pause
}

// NewMemPauser returns an empty MemPauser.
func NewMemPauser() *MemPauser { return &MemPauser{paused: map[Subject]Pause{}} }

func (m *MemPauser) PauseWrites(_ context.Context, p Pause) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.paused[p.Subject]; !ok {
		m.paused[p.Subject] = p
	}
	return nil
}

func (m *MemPauser) WritesPaused(_ context.Context, c core.Caller) (*Pause, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.paused[PauseSubject(c)]; ok {
		return &p, nil
	}
	return nil, nil
}

// Resume lifts the pause of s; it reports whether there was one.
func (m *MemPauser) Resume(s Subject) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.paused[s]
	delete(m.paused, s)
	return ok
}

// Paused lists the current pauses (tests).
func (m *MemPauser) Paused() []Pause {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Pause, 0, len(m.paused))
	for _, p := range m.paused {
		out = append(out, p)
	}
	return out
}

// rateLimit is the server's limiter state.
type rateLimit struct {
	cfg     RateLimitConfig
	limiter Limiter
	now     func() time.Time
	log     *slog.Logger

	mu      sync.Mutex
	denials map[Subject][]time.Time // limits per pause subject within the window
}

func newRateLimit(cfg *RateLimitConfig, now func() time.Time, log *slog.Logger) *rateLimit {
	if cfg == nil {
		return nil
	}
	rl := &rateLimit{cfg: *cfg, limiter: cfg.Limiter, now: now, log: log, denials: map[Subject][]time.Time{}}
	if rl.limiter == nil {
		rl.limiter = NewMemLimiter(now)
	}
	if rl.cfg.PersonFactor <= 0 {
		rl.cfg.PersonFactor = 1
	}
	if rl.cfg.PauseWindow <= 0 {
		rl.cfg.PauseWindow = time.Hour
	}
	return rl
}

// cost is what one request uses: n units of a class.
type cost struct {
	class Class
	n     int64
}

// writes reports whether costs include anything a pause stops.
func writes(costs []cost) bool {
	for _, c := range costs {
		if c.class == ClassWrite || c.class == ClassMerge || c.class == ClassUploadBytes {
			return true
		}
	}
	return false
}

// charges spreads costs over the caller's buckets (9.8 table): a session
// key pays to its session and its person, a person key to the person, a
// service (or build) key to itself.
func (rl *rateLimit) charges(c core.Caller, costs []cost) []Charge {
	person := Subject{SubjectPrincipal, c.Principal}
	personLimits := rl.cfg.Session.Times(rl.cfg.PersonFactor)
	type owner struct {
		s Subject
		l Limits
	}
	var owners []owner
	switch c.Kind {
	case core.KeySession:
		owners = []owner{{PauseSubject(c), rl.cfg.Session}, {person, personLimits}}
	case core.KeyPerson:
		owners = []owner{{person, personLimits}}
	default:
		owners = []owner{{Subject{SubjectKey, c.KeyID}, rl.cfg.Service}}
	}
	out := make([]Charge, 0, len(owners)*len(costs))
	for _, o := range owners {
		for _, k := range costs {
			out = append(out, Charge{Subject: o.s, Class: k.class, Rate: o.l.rate(k.class), N: k.n})
		}
	}
	return out
}

// admit runs the pause check and the limiter for one request. It sets the
// RateLimit-* headers and returns the error to answer with, or nil.
func (rl *rateLimit) admit(rc *reqCtx, costs []cost) error {
	if len(costs) == 0 {
		return nil
	}
	ctx := rc.r.Context()
	if writes(costs) && rl.cfg.Pauser != nil && pausable(rc.caller) {
		p, err := rl.cfg.Pauser.WritesPaused(ctx, rc.caller)
		if err != nil {
			// Fail open: a pause store outage must not stop all writes.
			rl.log.Error("reading write pause failed", "request_id", rc.ec.requestID, "err", err)
		} else if p != nil {
			return pausedError(rc.caller, p)
		}
	}
	d := rl.limiter.Take(ctx, rl.charges(rc.caller, costs))
	if d.Limit > 0 {
		h := rc.w.Header()
		h.Set("RateLimit-Limit", strconv.FormatInt(d.Limit, 10))
		h.Set("RateLimit-Remaining", strconv.FormatInt(max(d.Remaining, 0), 10))
		h.Set("RateLimit-Reset", strconv.FormatInt(ceilSeconds(d.Reset), 10))
	}
	if d.Allowed {
		return nil
	}
	rc.w.Header().Set("Retry-After", strconv.FormatInt(max(ceilSeconds(d.RetryAfter), 1), 10))
	rl.denied(ctx, rc, d)
	return &core.Error{Code: apierr.RateLimited,
		Message: "rate limit reached: " + string(d.Class) + " of this " + string(d.Subject.Kind),
		Details: map[string]any{
			"class":          string(d.Class),
			"subject":        string(d.Subject.Kind),
			"limit":          d.Limit,
			"window_seconds": int64(d.Window / time.Second),
		}}
}

// denied counts a limit against the caller's pause subject and pauses it
// on the PauseAfter-th within the window. Only limits of a session key's
// own bucket count: a full person bucket is the other sessions' doing, so
// it must not pause this one (9.8 pauses the session that was too fast).
func (rl *rateLimit) denied(ctx context.Context, rc *reqCtx, d Decision) {
	if rl.cfg.PauseAfter <= 0 || rl.cfg.Pauser == nil || !pausable(rc.caller) {
		return
	}
	s := PauseSubject(rc.caller)
	if d.Subject != s {
		return
	}
	now := rl.now()
	rl.mu.Lock()
	ts := rl.denials[s]
	keep := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < rl.cfg.PauseWindow {
			keep = append(keep, t)
		}
	}
	keep = append(keep, now)
	n := len(keep)
	if n >= rl.cfg.PauseAfter {
		delete(rl.denials, s)
	} else {
		rl.denials[s] = keep
	}
	// Drop subjects whose limits all left the window.
	for k, v := range rl.denials {
		if len(v) > 0 && now.Sub(v[len(v)-1]) >= rl.cfg.PauseWindow {
			delete(rl.denials, k)
		}
	}
	rl.mu.Unlock()
	if n < rl.cfg.PauseAfter {
		return
	}
	c := rc.caller
	err := rl.cfg.Pauser.PauseWrites(context.WithoutCancel(ctx), Pause{
		Subject: s, KeyID: c.KeyID, Principal: c.Principal, AgentSession: c.AgentSession,
		Reason: "rate_limited", Class: d.Class, Count: n, PausedAt: now,
	})
	if err != nil {
		rl.log.Error("pausing writes failed", "request_id", rc.ec.requestID, "subject", s.String(), "err", err)
	}
}

func pausedError(c core.Caller, p *Pause) error {
	key := p.KeyID
	if key == "" {
		key = c.KeyID
	}
	return &core.Error{Code: apierr.SessionPaused,
		Message: "writes of this session are paused after repeated rate limits; the key owner can resume them",
		Next:    []string{"hum key resume " + key + "  # run by the key owner"},
		Details: map[string]any{
			"key_id":        key,
			"agent_session": p.AgentSession,
			"paused_at":     p.PausedAt.UTC().Format(time.RFC3339),
			"reason":        p.Reason,
		}}
}

func ceilSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64(math.Ceil(d.Seconds()))
}

// Per-route costs (route.cost). A nil route.cost charges one read_files for
// a read and one write for a write; free routes set route.free.

func costWrite(*reqCtx) []cost { return []cost{{ClassWrite, 1}} }

func costMerge(*reqCtx) []cost { return []cost{{ClassWrite, 1}, {ClassMerge, 1}} }

// costBatchGet counts the files asked for; a body that does not parse
// counts as one, and the handler answers 400.
func costBatchGet(rc *reqCtx) []cost {
	var req struct {
		Files []json.RawMessage `json:"files"`
	}
	n := int64(1)
	if json.Unmarshal(rc.body, &req) == nil && len(req.Files) > 1 {
		n = int64(min(len(req.Files), MaxBatchGetFiles))
	}
	return []cost{{ClassReadFiles, n}}
}

// costUpload counts Content-Length against upload_bytes. A request with no
// bytes to count (an empty upload, or a missing or oversized length, which
// the handler rejects with 400 or 413) costs one write instead, so it is
// never free. The charge is made before core runs, so an upload this draft
// already had (200, AlreadyStaged) is charged like a new one (9.8).
func costUpload(rc *reqCtx) []cost {
	n := rc.r.ContentLength
	if n <= 0 || n > core.MaxUploadSize {
		return []cost{{ClassWrite, 1}}
	}
	return []cost{{ClassUploadBytes, n}}
}

// costStartUpload charges a multipart upload's declared size against
// upload_bytes when it starts (POST uploads:start, D46): the bytes go
// straight to object storage, so this is the only point the access layer
// sees them. A body that does not parse, a size with no bytes to charge
// (missing, zero or negative) or one over MaxMultipartSize (413) costs one
// write instead (9.8). A size of 100 MB or less is still charged as
// declared, though the handler answers it with 400. A size larger than the
// bucket drains a full bucket (MemLimiter.Take), so a session key can
// still start one 2 GiB upload an hour.
func costStartUpload(rc *reqCtx) []cost {
	var req struct {
		Size *int64 `json:"size"`
	}
	if json.Unmarshal(rc.body, &req) != nil || req.Size == nil ||
		*req.Size <= 0 || *req.Size > core.MaxMultipartSize {
		return []cost{{ClassWrite, 1}}
	}
	return []cost{{ClassUploadBytes, *req.Size}}
}

func (rt route) costs(rc *reqCtx) []cost {
	switch {
	case rt.free:
		return nil
	case rt.cost != nil:
		return rt.cost(rc)
	case rt.write != nil:
		return costWrite(rc)
	default:
		return []cost{{ClassReadFiles, 1}}
	}
}
