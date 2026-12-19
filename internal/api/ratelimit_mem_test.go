package api

import (
	"context"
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
