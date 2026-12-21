package pgcore

import (
	"errors"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// Limits of keep_days / keep_versions and the RetentionConfig defaults
// (Airing's review of #145).

// pgcore's parser caps keep_days at merge.MaxKeepDays and both keep values
// at MaxInt32 (the int columns), with reason bad_value as merge.keepValue.
func TestConfigParserKeepLimits(t *testing.T) {
	ok := []struct {
		in       string
		kv, kd   int
		wantName string
	}{
		{"keep_days: 36500", 0, merge.MaxKeepDays, "keep_days at the cap"},
		{"keep_versions: 2147483647", math.MaxInt32, 0, "keep_versions MaxInt32"},
	}
	for _, c := range ok {
		cfg, err := ConfigParser{}.Parse("/kb/", []byte("retention:\n  - paths: [a]\n    "+c.in+"\n"))
		if err != nil {
			t.Fatalf("%s: %v", c.wantName, err)
		}
		if len(cfg.Retention) != 1 || cfg.Retention[0].KeepVersions != c.kv || cfg.Retention[0].KeepDays != c.kd {
			t.Fatalf("%s: %+v", c.wantName, cfg.Retention)
		}
	}
	bad := []struct {
		key string
		n   int64
	}{
		{"keep_days", merge.MaxKeepDays + 1},
		{"keep_days", 200000},
		{"keep_days", math.MaxInt32},
		{"keep_days", math.MaxInt32 + 1},
		{"keep_versions", math.MaxInt32 + 1},
		{"keep_versions", math.MaxInt64},
	}
	for _, c := range bad {
		in := "retention:\n  - paths: [a]\n    " + c.key + ": " + strconv.FormatInt(c.n, 10) + "\n"
		_, err := ConfigParser{}.Parse("/kb/", []byte(in))
		var ce *core.Error
		if !errors.As(err, &ce) || ce.Code != apierr.InvalidArgument {
			t.Fatalf("%s %d: err %v, want INVALID_ARGUMENT", c.key, c.n, err)
		}
		d, _ := ce.Details.(*core.ConfigInvalidDetails)
		if d == nil || d.Line != 3 || d.Field != "retention[0]."+c.key || d.Reason != "bad_value" {
			t.Fatalf("%s %d: details %+v", c.key, c.n, ce.Details)
		}
	}
}

// Only {Enabled: true}: every other field takes the D26 initial value, so
// a deployment that turns the job on does not prune with no minimum age or
// reclaim with no grace period.
func TestRetentionConfigZeroFieldsDefault(t *testing.T) {
	pool := &pgxpool.Pool{} // New only checks it is set
	s, err := New(Config{Pool: pool, Retention: &RetentionConfig{Enabled: true}})
	must(t, err)
	want := RetentionConfig{Enabled: true, MinAge: core.RetentionMinAge, Grace: core.RetentionGracePeriod, SweepPaths: core.RetentionSweepPaths,
		MaxHold: RetentionMaxHold}
	if s.ret != want {
		t.Fatalf("ret = %+v, want %+v", s.ret, want)
	}
	// nil: the job off with the same values.
	s, err = New(Config{Pool: pool})
	must(t, err)
	if s.ret != DefaultRetentionConfig() || s.ret.Enabled {
		t.Fatalf("nil retention = %+v", s.ret)
	}
	// Values that are set are kept.
	set := RetentionConfig{Enabled: true, MinAge: time.Nanosecond, Grace: time.Hour, SweepPaths: 7, MaxHold: 2 * time.Hour}
	s, err = New(Config{Pool: pool, Retention: &set})
	must(t, err)
	if s.ret != set {
		t.Fatalf("ret = %+v, want %+v", s.ret, set)
	}
	// Negative durations are still rejected.
	for _, c := range []RetentionConfig{{MinAge: -time.Second}, {Grace: -time.Second}, {MaxHold: -time.Second}} {
		c := c
		if _, err := New(Config{Pool: pool, Retention: &c}); err == nil {
			t.Fatalf("negative %+v accepted", c)
		}
	}
}

// A rule stored before the parser cap with keep_days = MaxInt32 keeps every
// version, and its timer is written as a due_at PostgreSQL can hold instead
// of failing the batch. keep_days 36500 through the parser keeps them too.
func TestRetentionKeepDaysHugeKeepsAll(t *testing.T) {
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"state/**\"]\n    keep_days: 36500\n")
	seqs := e.versions("/kb/state/a.json", 5, day) // replaced at +1d .. +4d
	e.advance(25 * day)                            // replaced 26-29 days ago
	e.enqueue()
	rep := e.prune()
	if rep.Rows != 0 || rep.Requeued != 1 || len(e.intervals("/kb/state/a.json")) != 5 {
		t.Fatalf("keep_days 36500: prune %+v intervals %v", rep, e.intervals("/kb/state/a.json"))
	}
	due, reason, ok := e.queueRow("/kb/state/a.json")
	if !ok || reason != queueTimer || !due.Equal(e.csTime(seqs[1]).AddDate(0, 0, 36500)) {
		t.Fatalf("keep_days 36500: queue %v %d %v", due, reason, ok)
	}

	_, err := e.pool.Exec(e.ctx, `UPDATE retention_rules SET keep_days = $1`, int32(math.MaxInt32))
	must(t, err)
	_, err = e.pool.Exec(e.ctx, `UPDATE retention_queue SET due_at = $1`, e.clock.Now())
	must(t, err)
	rep = e.prune()
	if rep.Rows != 0 || rep.Requeued != 1 || len(e.intervals("/kb/state/a.json")) != 5 {
		t.Fatalf("keep_days MaxInt32: prune %+v intervals %v", rep, e.intervals("/kb/state/a.json"))
	}
	due, reason, ok = e.queueRow("/kb/state/a.json")
	if !ok || reason != queueTimer || !due.Equal(maxRetentionDue) {
		t.Fatalf("keep_days MaxInt32: queue %v %d %v", due, reason, ok)
	}
	e.checkInvariants()
}
