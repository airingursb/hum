package pgcore

import (
	"math"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// Pure tests of the keep/prune decision (proposal T1); no database.

var planT0 = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

// chain builds rows [seqs[0], seqs[1]), [seqs[1], seqs[2]) ... with the last
// one live; version i was written at day i.
func chain(seqs ...int64) []pvRow {
	var out []pvRow
	for i, s := range seqs {
		r := pvRow{from: s, size: 10, versionAt: planT0.Add(time.Duration(i) * 24 * time.Hour)}
		if i+1 < len(seqs) {
			r.to = seqs[i+1]
			r.replaced = planT0.Add(time.Duration(i+1) * 24 * time.Hour)
		}
		out = append(out, r)
	}
	return out
}

func rset(seq int64, rules ...core.RetentionRule) core.RetentionRuleSet {
	for i := range rules {
		rules[i].Ord = i + 1
		rules[i].Export = core.ExportSkip
	}
	return core.RetentionRuleSet{Repo: "/kb/", SourceSeq: seq, Rules: rules}
}

func segRanges(p pathPlan) [][3]int64 {
	var out [][3]int64
	for _, s := range p.segments {
		out = append(out, [3]int64{s.from, s.to, int64(s.changeCnt)})
	}
	return out
}

func eqRanges(t *testing.T, got pathPlan, want ...[3]int64) {
	t.Helper()
	g := segRanges(got)
	if len(g) != len(want) {
		t.Fatalf("segments %v, want %v", g, want)
	}
	for i := range g {
		if g[i] != want[i] {
			t.Fatalf("segments %v, want %v", g, want)
		}
	}
}

func TestPlanKeepVersions(t *testing.T) {
	set := rset(1, core.RetentionRule{Pattern: "state/**", KeepVersions: 2})
	in := planInput{rel: "state/a", rows: chain(2, 3, 4, 5, 6), head: set, sets: []core.RetentionRuleSet{set},
		now: planT0.Add(30 * 24 * time.Hour), minAge: 24 * time.Hour, recheck: time.Hour}
	p := planPath(in)
	eqRanges(t, p, [3]int64{2, 5, 3})
	if p.nextDue != nil || p.deferred {
		t.Fatalf("plan %+v", p)
	}
	s := p.segments[0]
	if !s.firstAt.Equal(planT0) || !s.lastAt.Equal(planT0.Add(2*24*time.Hour)) || s.bytes != 30 {
		t.Fatalf("segment %+v", s)
	}
}

func TestPlanKeepDaysAndMinAge(t *testing.T) {
	set := rset(1, core.RetentionRule{Pattern: "state/**", KeepDays: 2})
	// replaced at day 1, 2, 3, 4; now = day 4 + 1h: rows replaced after day
	// 2+1h are kept, the earliest of them (day 3) expires at day 5.
	now := planT0.Add(4*24*time.Hour + time.Hour)
	in := planInput{rel: "state/a", rows: chain(2, 3, 4, 5, 6), head: set, sets: []core.RetentionRuleSet{set},
		now: now, minAge: 24 * time.Hour, recheck: time.Hour}
	p := planPath(in)
	eqRanges(t, p, [3]int64{2, 4, 2})
	if p.nextDue == nil || !p.nextDue.Equal(planT0.Add(5*24*time.Hour)) || p.reason != queueTimer {
		t.Fatalf("next due %v reason %d", p.nextDue, p.reason)
	}
	// min age alone (keep_versions 1): replaced 1h ago -> kept until +24h.
	set = rset(1, core.RetentionRule{Pattern: "state/**", KeepVersions: 1})
	in.head, in.sets = set, []core.RetentionRuleSet{set}
	p = planPath(in)
	eqRanges(t, p, [3]int64{2, 5, 3})
	if p.nextDue == nil || !p.nextDue.Equal(planT0.Add(5*24*time.Hour)) {
		t.Fatalf("min age due %v", p.nextDue)
	}
}

func TestPlanProtectedSplitsSegments(t *testing.T) {
	set := rset(1, core.RetentionRule{Pattern: "**", KeepVersions: 1})
	in := planInput{rel: "x", rows: chain(2, 3, 4, 5, 6), head: set, sets: []core.RetentionRuleSet{set},
		protected: []int64{3}, now: planT0.Add(100 * 24 * time.Hour), minAge: 24 * time.Hour, recheck: time.Hour}
	p := planPath(in)
	eqRanges(t, p, [3]int64{2, 3, 1}, [3]int64{4, 6, 2})
	if !p.deferred || p.reason != queueProtected || !p.nextDue.Equal(in.now.Add(time.Hour)) {
		t.Fatalf("plan %+v", p)
	}
}

func TestPlanGapSplitsSegments(t *testing.T) {
	set := rset(1, core.RetentionRule{Pattern: "**", KeepVersions: 1})
	// deleted at 4, re-added at 7: [2,3) [3,4) [7,8) [8,-)
	rows := []pvRow{{from: 2, to: 3, replaced: planT0}, {from: 3, to: 4, replaced: planT0},
		{from: 7, to: 8, replaced: planT0}, {from: 8}}
	p := planPath(planInput{rel: "x", rows: rows, head: set, sets: []core.RetentionRuleSet{set}, now: planT0.Add(100 * 24 * time.Hour)})
	eqRanges(t, p, [3]int64{2, 4, 2}, [3]int64{7, 8, 1})
}

// A row is only eligible when every version in it was under a rule of the
// set in force then (12.11 item 4); the limits come from the head set.
func TestPlanEligibilityAcrossRuleSets(t *testing.T) {
	s5 := rset(5, core.RetentionRule{Pattern: "**", KeepVersions: 1})
	s8 := rset(8) // section removed at 8 ...
	s10 := rset(10, core.RetentionRule{Pattern: "**", KeepVersions: 1})
	sets := []core.RetentionRuleSet{s5, s8, s10}
	// rows [3,6) [6,9) [9,11) [11,12) [12,-)
	p := planPath(planInput{rel: "x", rows: chain(3, 6, 9, 11, 12), head: s10, sets: sets, now: planT0.Add(100 * 24 * time.Hour)})
	// [3,6): 3 and 4 had no rule; [6,9) crosses set 8 (no rule); [9,11)
	// starts under set 8: all kept. [11,12) is fully under set 10.
	eqRanges(t, p, [3]int64{11, 12, 1})
}

func TestPlanHeadRuleDecides(t *testing.T) {
	// Lowest Ord wins: "a/**" (ord 1) keeps 1, "**" (ord 2) keeps 3.
	set := rset(1, core.RetentionRule{Pattern: "a/**", KeepVersions: 1}, core.RetentionRule{Pattern: "**", KeepVersions: 3})
	now := planT0.Add(100 * 24 * time.Hour)
	p := planPath(planInput{rel: "a/x", rows: chain(2, 3, 4, 5, 6), head: set, sets: []core.RetentionRuleSet{set}, now: now})
	eqRanges(t, p, [3]int64{2, 6, 4})
	p = planPath(planInput{rel: "b/x", rows: chain(2, 3, 4, 5, 6), head: set, sets: []core.RetentionRuleSet{set}, now: now})
	eqRanges(t, p, [3]int64{2, 4, 2})
	// Head set without a rule for the path: nothing pruned.
	head := rset(20, core.RetentionRule{Pattern: "other/**", KeepVersions: 1})
	p = planPath(planInput{rel: "a/x", rows: chain(2, 3, 4, 5, 6), head: head, sets: []core.RetentionRuleSet{set, head}, now: now})
	if !p.noRule || len(p.segments) != 0 {
		t.Fatalf("plan %+v", p)
	}
	// Trailing ** does not match zero segments: "a/**" does not match "a".
	p = planPath(planInput{rel: "a", rows: chain(2, 3, 4), head: rset(1, core.RetentionRule{Pattern: "a/**", KeepVersions: 1}),
		sets: []core.RetentionRuleSet{rset(1, core.RetentionRule{Pattern: "a/**", KeepVersions: 1})}, now: now})
	if !p.noRule {
		t.Fatalf("a/** matched a: %+v", p)
	}
}

// keep_days beyond what a time.Duration holds (106751 days) must still keep
// every version (Airing's #145 review: 200000 and 1000000 pruned the four
// versions replaced 26-29 days ago). A stored rule can predate the parser
// cap (merge.MaxKeepDays), so the plan handles MaxInt32 too; its expiry is
// saturated to a time retention_queue.due_at can hold.
func TestPlanKeepDaysHugeKeepsAll(t *testing.T) {
	// replaced at day 1..4, now day 30: 26-29 days ago.
	now := planT0.Add(30 * 24 * time.Hour)
	firstReplaced := planT0.Add(24 * time.Hour)
	for _, c := range []struct {
		days int
		due  time.Time
	}{
		{36500, firstReplaced.AddDate(0, 0, 36500)},
		{200000, firstReplaced.AddDate(0, 0, 200000)},
		{1000000, firstReplaced.AddDate(0, 0, 1000000)}, // year 4764
		{math.MaxInt32, maxRetentionDue},
	} {
		set := rset(1, core.RetentionRule{Pattern: "state/**", KeepDays: c.days})
		p := planPath(planInput{rel: "state/a", rows: chain(2, 3, 4, 5, 6), head: set, sets: []core.RetentionRuleSet{set},
			now: now, minAge: 24 * time.Hour, recheck: time.Hour})
		if len(p.segments) != 0 {
			t.Fatalf("keep_days %d pruned %v", c.days, segRanges(p))
		}
		if p.nextDue == nil || p.reason != queueTimer || !p.nextDue.Equal(c.due) {
			t.Fatalf("keep_days %d: next due %v reason %d, want %v", c.days, p.nextDue, p.reason, c.due)
		}
		if p.nextDue.After(maxRetentionDue) {
			t.Fatalf("keep_days %d: due %v past the timestamptz cap", c.days, p.nextDue)
		}
	}
}

// keep_days counts days on the UTC calendar: a row replaced at a time in a
// zone with DST (as pgx may return) still expires exactly days*24h later.
func TestPlanKeepDaysUTC(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	// 2027-03-13 12:00 EST; DST starts on 2027-03-14.
	replaced := time.Date(2027, 3, 13, 12, 0, 0, 0, loc)
	want := replaced.Add(2 * 24 * time.Hour)
	if got := keepDaysUntil(replaced, 2); !got.Equal(want) {
		t.Fatalf("keepDaysUntil = %v, want %v", got, want)
	}
}

// Only a matched rule with export: skip makes a version eligible (12.11
// item 4): a rule with another export mode means git export may need the
// content, so nothing is pruned.
func TestPlanEligibleNeedsExportSkip(t *testing.T) {
	set := core.RetentionRuleSet{Repo: "/kb/", SourceSeq: 1, Rules: []core.RetentionRule{
		{Ord: 1, Pattern: "**", KeepVersions: 1}, // Export zero: not skip
	}}
	now := planT0.Add(100 * 24 * time.Hour)
	p := planPath(planInput{rel: "x", rows: chain(2, 3, 4, 5), head: set, sets: []core.RetentionRuleSet{set}, now: now})
	if len(p.segments) != 0 {
		t.Fatalf("pruned without export skip: %v", segRanges(p))
	}
	// Same rows, the set before them had skip but the later one does not:
	// a row crossing into it is not eligible either.
	skip := rset(1, core.RetentionRule{Pattern: "**", KeepVersions: 1})
	noSkip := core.RetentionRuleSet{Repo: "/kb/", SourceSeq: 4, Rules: []core.RetentionRule{{Ord: 1, Pattern: "**", KeepVersions: 1}}}
	p = planPath(planInput{rel: "x", rows: chain(2, 3, 4, 5), head: skip, sets: []core.RetentionRuleSet{skip, noSkip}, now: now})
	// [2,3) is all under set 1 (skip); [3,4) too; [4,5) under set 4: kept.
	eqRanges(t, p, [3]int64{2, 4, 2})
	if !eligible([]core.RetentionRuleSet{skip}, "x", 2, 3) || eligible([]core.RetentionRuleSet{noSkip}, "x", 4, 5) {
		t.Fatal("eligible ignores export mode")
	}
}
