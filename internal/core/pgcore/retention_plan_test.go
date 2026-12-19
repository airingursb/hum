package pgcore

import (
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
