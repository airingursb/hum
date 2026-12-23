package pgcore

import (
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// HUM_RETENTION_MAX_HOLD (Airing in #135): a hold on any repo stops object
// deletion for the whole deployment, so HoldRetention refuses an until later
// than now + RetentionConfig.MaxHold (default RetentionMaxHold, 30 days).

// holdRow is the repos row's hold columns.
func (e *env) holdRow(repo string) (until *time.Time, reason *string) {
	e.t.Helper()
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT retention_hold_until, retention_hold_reason FROM repos WHERE name = $1`, repo).Scan(&until, &reason))
	return until, reason
}

// wantHoldRefused checks that a hold until `until` is INVALID_ARGUMENT, names
// the limit in its message, and leaves the repos row and audit_log as they
// were.
func (e *env) wantHoldRefused(until time.Time, limit string) {
	e.t.Helper()
	wantUntil, wantReason := e.holdRow("kb")
	audits := e.count64(`SELECT count(*) FROM audit_log`)
	_, err := e.svc.HoldRetention(e.ctx, e.admin, core.RetentionHoldRequest{Repo: "kb", Until: until, Reason: "too long"})
	ce := wantCode(e.t, err, apierr.InvalidArgument)
	if !strings.Contains(ce.Message, "HUM_RETENTION_MAX_HOLD") || !strings.Contains(ce.Message, limit) {
		e.t.Fatalf("message %q does not state the limit %q", ce.Message, limit)
	}
	gotUntil, gotReason := e.holdRow("kb")
	if (gotUntil == nil) != (wantUntil == nil) || (gotUntil != nil && !gotUntil.Equal(*wantUntil)) ||
		(gotReason == nil) != (wantReason == nil) || (gotReason != nil && *gotReason != *wantReason) {
		e.t.Fatalf("refused hold changed the repo: until %v reason %v, was %v %v", gotUntil, gotReason, wantUntil, wantReason)
	}
	if n := e.count64(`SELECT count(*) FROM audit_log`); n != audits {
		e.t.Fatalf("refused hold wrote %d audit rows", n-audits)
	}
}

func (e *env) wantHoldOK(until time.Time) {
	e.t.Helper()
	st, err := e.svc.HoldRetention(e.ctx, e.admin, core.RetentionHoldRequest{Repo: "kb", Until: until, Reason: "ok"})
	must(e.t, err)
	if st.HoldUntil == nil || !st.HoldUntil.Equal(until) {
		e.t.Fatalf("status %+v, want hold until %v", st, until)
	}
	got, _ := e.holdRow("kb")
	if got == nil || !got.Equal(until) {
		e.t.Fatalf("stored hold %v, want %v", got, until)
	}
}

// Default: a config that leaves MaxHold zero (as R6 does when
// HUM_RETENTION_MAX_HOLD is unset) gets 30 days. now + 30 days is accepted,
// one second or one microsecond more is refused with nothing written.
func TestRetentionHoldMaxDefault(t *testing.T) {
	e := newRetEnv(t)
	e.svc.ret = withRetentionDefaults(RetentionConfig{Enabled: true, MinAge: day, Grace: 7 * day})
	if e.svc.ret.MaxHold != 30*day || RetentionMaxHold != 30*day {
		t.Fatalf("MaxHold %v, RetentionMaxHold %v", e.svc.ret.MaxHold, RetentionMaxHold)
	}
	now := e.clock.Now()
	e.wantHoldRefused(now.Add(30*day+time.Second), "30 days")
	e.wantHoldRefused(now.Add(30*day+time.Microsecond), "30 days")
	e.wantHoldRefused(now.Add(365*day), "30 days")
	if n := e.count64(`SELECT count(*) FROM repos WHERE retention_hold_until IS NOT NULL`); n != 0 {
		t.Fatal("refused hold set a hold")
	}

	e.wantHoldOK(now.Add(30 * day))
	if n := e.count64(`SELECT count(*) FROM audit_log WHERE action = 'retention.hold' AND result = 1`); n != 1 {
		t.Fatalf("hold audit %d", n)
	}

	// A refusal while a hold is in place keeps that hold and its reason.
	e.wantHoldRefused(now.Add(31*day), "30 days")
	if u, r := e.holdRow("kb"); u == nil || !u.Equal(now.Add(30*day)) || r == nil || *r != "ok" {
		t.Fatalf("existing hold changed: %v %v", u, r)
	}

	// The limit is measured from the call: ten days later, now + 30 days is
	// accepted again (40 days after the first call).
	e.advance(10 * day)
	e.wantHoldOK(e.clock.Now().Add(30 * day))
	e.wantHoldRefused(e.clock.Now().Add(30*day+time.Second), "30 days")
	e.checkInvariants()
}

// A configured MaxHold replaces the default, both shorter and longer.
func TestRetentionHoldMaxConfigured(t *testing.T) {
	e := newRetEnv(t)
	e.svc.ret = withRetentionDefaults(RetentionConfig{Enabled: true, MinAge: day, Grace: 7 * day, MaxHold: 2 * time.Hour})
	if e.svc.ret.MaxHold != 2*time.Hour {
		t.Fatalf("configured MaxHold replaced: %v", e.svc.ret.MaxHold)
	}
	now := e.clock.Now()
	e.wantHoldRefused(now.Add(2*time.Hour+time.Second), "2h0m0s")
	e.wantHoldRefused(now.Add(day), "2h0m0s") // under the default, over the configured cap
	e.wantHoldOK(now.Add(2 * time.Hour))

	e.svc.ret.MaxHold = 90 * day
	e.wantHoldOK(now.Add(60 * day)) // over the default, under the configured cap
	e.wantHoldOK(now.Add(90 * day))
	e.wantHoldRefused(now.Add(90*day+time.Second), "90 days")
	if n := e.count64(`SELECT count(*) FROM audit_log WHERE action = 'retention.hold'`); n != 3 {
		t.Fatalf("hold audit %d, want 3 (accepted holds only)", n)
	}
	e.checkInvariants()
}

// New: nil and {Enabled} configs get the 30-day default, a set MaxHold is
// kept, a negative one is refused.
func TestRetentionConfigMaxHold(t *testing.T) {
	if DefaultRetentionConfig().MaxHold != RetentionMaxHold {
		t.Fatalf("default %v", DefaultRetentionConfig().MaxHold)
	}
	if got := withRetentionDefaults(RetentionConfig{}).MaxHold; got != RetentionMaxHold {
		t.Fatalf("zero MaxHold -> %v", got)
	}
	if got := withRetentionDefaults(RetentionConfig{MaxHold: time.Minute}).MaxHold; got != time.Minute {
		t.Fatalf("set MaxHold -> %v", got)
	}
	for d, want := range map[time.Duration]string{
		30 * day:       "30 days",
		day:            "1 day",
		2 * time.Hour:  "2h0m0s",
		36 * time.Hour: "36h0m0s",
	} {
		if got := holdDuration(d); got != want {
			t.Fatalf("holdDuration(%v) = %q, want %q", d, got, want)
		}
	}
}
