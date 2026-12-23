package api

import (
	"context"
	"math"
	"sync"
	"time"
)

// Rate limiting (9.8, D26, issue #83). The HTTP layer charges every
// authenticated request to one or more token buckets before it calls core:
// a session key to its agent session and to its person, a person key to the
// person, a service key to the key itself. Each bucket counts one class of
// work. A request that does not fit gets 429 RATE_LIMITED before a write
// reserves its Idempotency-Key, so the same key can be sent again as is.
//
// v0.1/v0.2 keep the buckets in the memory of one humd process (D26); the
// Limiter interface is what a PG or Redis implementation would replace.

// Class is what a bucket counts.
type Class string

const (
	ClassReadFiles   Class = "read_files"   // files read (batchGet counts each)
	ClassWrite       Class = "write"        // write requests
	ClassMerge       Class = "merge"        // merges (also charged as a write)
	ClassUploadBytes Class = "upload_bytes" // bytes of PUT .../uploads/{sha256}, and the declared size of uploads:start
)

// SubjectKind is who a bucket belongs to. It is also the "subject" sent in
// RATE_LIMITED details, which never carries the id itself.
type SubjectKind string

const (
	SubjectKey       SubjectKind = "key"       // key:<key_id> (service keys, session keys without a session)
	SubjectSession   SubjectKind = "session"   // session:<principal>/<agent_session>
	SubjectPrincipal SubjectKind = "principal" // principal:<principal>, all keys of a person together
)

// Subject names one bucket owner.
type Subject struct {
	Kind SubjectKind
	ID   string
}

func (s Subject) String() string { return string(s.Kind) + ":" + s.ID }

// Rate is a bucket's size: Limit units refill evenly over Window, and at
// most Limit can be spent at once. Limit <= 0 means unlimited.
type Rate struct {
	Limit  int64
	Window time.Duration
}

// Charge is n units of class to subject's bucket of the given rate.
type Charge struct {
	Subject Subject
	Class   Class
	Rate    Rate
	N       int64
}

// Decision is the outcome of Take.
type Decision struct {
	// Allowed is true when every charge fit; then all were taken. When it
	// is false none was taken.
	Allowed bool
	// The bucket the decision is about: the first one (in charge order)
	// that did not fit, or, when allowed, the one with the smallest share
	// left. Zero when no charge had a limit.
	Subject Subject
	Class   Class
	Limit   int64
	Window  time.Duration
	// Remaining is what is left in that bucket after this request (when
	// allowed) or now (when not).
	Remaining int64
	// Reset is how long until that bucket is full again.
	Reset time.Duration
	// RetryAfter is how long until the request would fit (denied only):
	// the longest wait of all the buckets that are short, not only of the
	// one named above.
	RetryAfter time.Duration
}

// Limiter takes charges atomically: all of them or none.
type Limiter interface {
	Take(ctx context.Context, charges []Charge) Decision
}

// MemLimiter is an in-process token-bucket Limiter: one bucket per
// subject and class. Buckets that have refilled and stayed idle for
// MemLimiterIdle are dropped.
type MemLimiter struct {
	now func() time.Time

	mu        sync.Mutex
	buckets   map[bucketKey]*bucket
	lastSweep time.Time
}

// MemLimiterIdle is how long a full bucket is kept after its last use.
const MemLimiterIdle = 10 * time.Minute

type bucketKey struct {
	subject Subject
	class   Class
}

type bucket struct {
	tokens float64
	at     time.Time // when tokens was computed
	rate   Rate
}

// NewMemLimiter returns an empty MemLimiter on clock now (time.Now if nil).
func NewMemLimiter(now func() time.Time) *MemLimiter {
	if now == nil {
		now = time.Now
	}
	return &MemLimiter{now: now, buckets: map[bucketKey]*bucket{}}
}

// perSecond is the refill rate of r.
func (r Rate) perSecond() float64 { return float64(r.Limit) / r.Window.Seconds() }

func (r Rate) limited() bool { return r.Limit > 0 && r.Window > 0 }

// level returns b's tokens at t (no refill for t before b.at).
func (b *bucket) level(t time.Time) float64 {
	el := t.Sub(b.at).Seconds()
	if el < 0 {
		el = 0
	}
	return math.Min(float64(b.rate.Limit), b.tokens+el*b.rate.perSecond())
}

func secs(f float64) time.Duration {
	if f <= 0 {
		return 0
	}
	return time.Duration(math.Ceil(f * float64(time.Second)))
}

// Take implements Limiter.
func (m *MemLimiter) Take(_ context.Context, charges []Charge) Decision {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep(now)

	type pending struct {
		b     *bucket
		c     Charge
		n     float64
		at    time.Time
		level float64
	}
	ps := make([]pending, 0, len(charges))
	for _, c := range charges {
		if !c.Rate.limited() || c.N <= 0 {
			continue
		}
		k := bucketKey{c.Subject, c.Class}
		b := m.buckets[k]
		if b == nil || b.rate != c.Rate {
			// New bucket, or its configured rate changed: start full.
			b = &bucket{tokens: float64(c.Rate.Limit), at: now, rate: c.Rate}
			m.buckets[k] = b
		}
		n := float64(c.N)
		if n > float64(c.Rate.Limit) {
			// A single request larger than the bucket could never fit; let
			// it drain a full bucket instead.
			n = float64(c.Rate.Limit)
		}
		// A clock that went backwards must not move b.at back too: the
		// bucket would refill the same span twice once the clock is past
		// b.at again. Read and store it at b.at until then.
		at := now
		if at.Before(b.at) {
			at = b.at
		}
		ps = append(ps, pending{b: b, c: c, n: n, at: at, level: b.level(at)})
	}
	var denied *Decision
	for _, p := range ps {
		if p.level >= p.n {
			continue
		}
		rps := p.c.Rate.perSecond()
		retry := secs((p.n - p.level) / rps)
		if denied == nil {
			denied = &Decision{
				Subject: p.c.Subject, Class: p.c.Class, Limit: p.c.Rate.Limit, Window: p.c.Rate.Window,
				Remaining: int64(math.Floor(p.level)),
				Reset:     secs((float64(p.c.Rate.Limit) - p.level) / rps),
			}
		}
		// The request fits only once every short bucket has refilled.
		denied.RetryAfter = max(denied.RetryAfter, retry)
	}
	if denied != nil {
		return *denied
	}
	d := Decision{Allowed: true}
	share := math.Inf(1)
	for _, p := range ps {
		left := p.level - p.n
		p.b.tokens, p.b.at = left, p.at
		if s := left / float64(p.c.Rate.Limit); s < share {
			share = s
			d.Subject, d.Class, d.Limit, d.Window = p.c.Subject, p.c.Class, p.c.Rate.Limit, p.c.Rate.Window
			d.Remaining = int64(math.Floor(left))
			d.Reset = secs((float64(p.c.Rate.Limit) - left) / p.c.Rate.perSecond())
		}
	}
	return d
}

// sweep drops buckets that are full again and idle; at most once a minute.
func (m *MemLimiter) sweep(now time.Time) {
	if now.Sub(m.lastSweep) < time.Minute {
		return
	}
	m.lastSweep = now
	for k, b := range m.buckets {
		if now.Sub(b.at) >= MemLimiterIdle && b.level(now) >= float64(b.rate.Limit) {
			delete(m.buckets, k)
		}
	}
}

// Len reports how many buckets are kept (tests).
func (m *MemLimiter) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.buckets)
}
