package api

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestMemLimiter(t *testing.T) {
	now := t0
	m := NewMemLimiter(func() time.Time { return now })
	ctx := context.Background()
	a := Subject{SubjectSession, "user:x/s"}
	b := Subject{SubjectPrincipal, "user:x"}
	ch := func(s Subject, r Rate, n int64) Charge { return Charge{Subject: s, Class: ClassWrite, Rate: r, N: n} }
	small := Rate{Limit: 2, Window: time.Second}
	big := Rate{Limit: 10, Window: time.Second}

	if d := m.Take(ctx, []Charge{ch(a, small, 2), ch(b, big, 2)}); !d.Allowed || d.Subject != a || d.Remaining != 0 || d.Reset != time.Second {
		t.Fatalf("first take = %+v", d)
	}
	// a is empty: nothing is taken from b either.
	d := m.Take(ctx, []Charge{ch(a, small, 1), ch(b, big, 1)})
	if d.Allowed || d.Subject != a || d.RetryAfter != 500*time.Millisecond {
		t.Fatalf("denied take = %+v", d)
	}
	if d := m.Take(ctx, []Charge{ch(b, big, 8)}); !d.Allowed || d.Remaining != 0 {
		t.Fatalf("b after a denial = %+v", d)
	}
	// Half a window refills half.
	now = now.Add(500 * time.Millisecond)
	if d := m.Take(ctx, []Charge{ch(a, small, 1)}); !d.Allowed || d.Remaining != 0 {
		t.Fatalf("after refill = %+v", d)
	}
	// Unlimited and zero charges are skipped.
	if d := m.Take(ctx, []Charge{ch(a, Rate{}, 5), ch(b, big, 0)}); !d.Allowed || d.Limit != 0 {
		t.Fatalf("no limits = %+v", d)
	}
	// A request larger than the bucket drains a full bucket.
	c := Subject{SubjectKey, "k_big"}
	if d := m.Take(ctx, []Charge{ch(c, small, 50)}); !d.Allowed || d.Remaining != 0 {
		t.Fatalf("oversized = %+v", d)
	}
	if d := m.Take(ctx, []Charge{ch(c, small, 50)}); d.Allowed || d.RetryAfter != time.Second {
		t.Fatalf("oversized again = %+v", d)
	}
	// Idle full buckets are dropped.
	if m.Len() != 3 {
		t.Fatalf("buckets = %d", m.Len())
	}
	now = now.Add(MemLimiterIdle)
	m.Take(ctx, nil)
	if m.Len() != 0 {
		t.Fatalf("buckets after idle = %d", m.Len())
	}
}

// A changed rate starts a fresh bucket.
func TestMemLimiterRateChange(t *testing.T) {
	m := NewMemLimiter(func() time.Time { return t0 })
	s := Subject{SubjectKey, "k"}
	m.Take(context.Background(), []Charge{{Subject: s, Class: ClassWrite, Rate: Rate{1, time.Minute}, N: 1}})
	if d := m.Take(context.Background(), []Charge{{Subject: s, Class: ClassWrite, Rate: Rate{5, time.Minute}, N: 1}}); !d.Allowed || d.Remaining != 4 {
		t.Fatalf("after rate change = %+v", d)
	}
}

// When several buckets are short, RetryAfter is the longest wait, while
// the decision still names the first short bucket.
func TestMemLimiterRetryAfterMax(t *testing.T) {
	now := t0
	m := NewMemLimiter(func() time.Time { return now })
	ctx := context.Background()
	sess := Subject{SubjectSession, "user:x/s"}
	person := Subject{SubjectPrincipal, "user:x"}
	fast := Rate{Limit: 10, Window: 10 * time.Second}  // 1 a second back
	slow := Rate{Limit: 10, Window: 100 * time.Second} // 1 every 10 s back
	both := []Charge{
		{Subject: sess, Class: ClassWrite, Rate: fast, N: 1},
		{Subject: person, Class: ClassWrite, Rate: slow, N: 1},
	}
	for i := 0; i < 10; i++ {
		if d := m.Take(ctx, both); !d.Allowed {
			t.Fatalf("take %d = %+v", i, d)
		}
	}
	d := m.Take(ctx, both)
	if d.Allowed || d.Subject != sess || d.RetryAfter != 10*time.Second {
		t.Fatalf("both short = %+v, want subject %v and RetryAfter 10s", d, sess)
	}
	// After the session's wait only the person is short.
	now = now.Add(time.Second)
	if d := m.Take(ctx, both); d.Allowed || d.Subject != person || d.RetryAfter != 9*time.Second {
		t.Fatalf("person short = %+v", d)
	}
	now = now.Add(9 * time.Second)
	if d := m.Take(ctx, both); !d.Allowed {
		t.Fatalf("after RetryAfter = %+v", d)
	}
}

// A clock that goes backwards neither refills a bucket nor makes the time
// it went back count twice once it is past the bucket's last use again.
func TestMemLimiterClockBackwards(t *testing.T) {
	now := t0
	m := NewMemLimiter(func() time.Time { return now })
	ctx := context.Background()
	s := Subject{SubjectSession, "user:x/s"}
	r := Rate{Limit: 10, Window: 10 * time.Second} // 1 a second back
	take := func(n int64) Decision {
		return m.Take(ctx, []Charge{{Subject: s, Class: ClassWrite, Rate: r, N: n}})
	}
	if d := take(4); !d.Allowed || d.Remaining != 6 {
		t.Fatalf("at t0 = %+v", d)
	}
	// Five seconds back: no refill, and spending there does not move the
	// bucket's clock back.
	now = t0.Add(-5 * time.Second)
	if d := take(6); !d.Allowed || d.Remaining != 0 {
		t.Fatalf("clock 5 s back = %+v", d)
	}
	if d := take(1); d.Allowed || d.RetryAfter != time.Second {
		t.Fatalf("empty, clock 5 s back = %+v", d)
	}
	// One second after t0 one token is back, not six.
	now = t0.Add(time.Second)
	if d := take(1); !d.Allowed || d.Remaining != 0 {
		t.Fatalf("1 s after t0 = %+v", d)
	}
	if d := take(1); d.Allowed {
		t.Fatalf("second take 1 s after t0 = %+v", d)
	}
}

// Concurrent takes never hand out more than a bucket holds, and a denied
// take spends nothing from the other bucket (run under -race).
func TestMemLimiterConcurrent(t *testing.T) {
	m := NewMemLimiter(func() time.Time { return t0 })
	ctx := context.Background()
	r := Rate{Limit: 100, Window: time.Hour}
	sess := []Subject{{SubjectSession, "user:x/a"}, {SubjectSession, "user:x/b"}}
	person := Subject{SubjectPrincipal, "user:x"}
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := map[Subject]int{}
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(s Subject) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				d := m.Take(ctx, []Charge{
					{Subject: s, Class: ClassWrite, Rate: Rate{Limit: 60, Window: time.Hour}, N: 1},
					{Subject: person, Class: ClassWrite, Rate: r, N: 1},
				})
				if d.Allowed {
					mu.Lock()
					allowed[s]++
					mu.Unlock()
				}
			}
		}(sess[g%2])
	}
	wg.Wait()
	a, b := allowed[sess[0]], allowed[sess[1]]
	if a+b != 100 || a > 60 || b > 60 {
		t.Fatalf("allowed %d + %d, want 100 in all and at most 60 each", a, b)
	}
	if d := m.Take(ctx, []Charge{{Subject: person, Class: ClassWrite, Rate: r, N: 1}}); d.Allowed || d.Remaining != 0 {
		t.Fatalf("person after = %+v", d)
	}
}
