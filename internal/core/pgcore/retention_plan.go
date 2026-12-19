package pgcore

import (
	"sort"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// The keep/prune decision of the prune job (6.13 step 2, proposal 4.3 step
// 4) as a pure function, so it can be tested without a database. PruneBatch
// loads the rows, the rule sets, the changeset times and the protected
// versions, calls planPath for each path and writes what it returns.

// retentionMatcher is the one matcher the prune job, GET /retention and git
// export agree on (D42, #131): lowest Ord wins, a trailing ** never matches
// zero segments.
var retentionMatcher core.RetentionMatcher = merge.RetentionMatcher{}

// Queue reasons (retention_queue.reason).
const (
	queueChanged   int16 = 1 // incremental: the path changed
	queueTimer     int16 = 2 // a version kept by min age / keep_days expires at due_at
	queueRuleSet   int16 = 3 // rule set changed (sweep)
	queueProtected int16 = 4 // kept for a protected version; re-check later
)

// pvRow is one main path_versions row of a path. to == 0 is the live row.
type pvRow struct {
	from, to  int64
	blob      []byte
	size      int64
	parentID  int64
	nameFold  string
	versionAt time.Time // changesets.created_at of from
	replaced  time.Time // changesets.created_at of to (zero for the live row)
}

// pruneSegment is a run of pruned rows joined end to start: [from, to).
type pruneSegment struct {
	from, to  int64
	rows      []pvRow
	firstAt   time.Time // version time of the first row
	lastAt    time.Time // version time of the last row (the latest pruned version)
	bytes     int64
	parentID  int64
	nameFold  string
	changeCnt int
}

type pathPlan struct {
	// noRule: the head rule set has no rule for the path; nothing is pruned
	// and the queue row is dropped.
	noRule   bool
	segments []pruneSegment
	// nextDue/reason: when to look at the path again; nil drops the queue row.
	nextDue  *time.Time
	reason   int16
	deferred bool // some row is kept only because it covers a protected version
}

type planInput struct {
	rel       string                  // repo-relative path
	rows      []pvRow                 // all main rows of the path, from_seq ascending, live row last if any
	head      core.RetentionRuleSet   // rule set at the head of main: sets the limits (Q5)
	sets      []core.RetentionRuleSet // every rule set of the repo, source_seq ascending: eligibility
	protected []int64                 // protected main seqs, ascending
	now       time.Time
	minAge    time.Duration
	recheck   time.Duration // RetentionDeferRecheck
}

func planPath(in planInput) pathPlan {
	var p pathPlan
	rule := retentionMatcher.Match(in.head, in.rel)
	if rule == nil {
		p.noRule = true
		return p
	}
	n := len(in.rows)
	var timerDue *time.Time
	protectedKept := false
	prune := make([]bool, n)
	for i, r := range in.rows {
		switch {
		case i == n-1, r.to == 0: // the latest row, live or not
			continue
		case rule.KeepVersions > 0 && i >= n-rule.KeepVersions:
			continue
		case !eligible(in.sets, in.rel, r.from, r.to):
			// Some version of the row was not under a retention rule when it
			// was written: git export may need its content (12.11 item 4).
			continue
		}
		// Time conditions: kept until the latest of them expires.
		var until time.Time
		if rule.KeepDays > 0 {
			// AddDate, not Duration(KeepDays) * 24h: a Duration overflows
			// past 106751 days and the product wraps negative, which read
			// as "already expired" and pruned what keep_days had to keep.
			if t := keepDaysUntil(r.replaced, rule.KeepDays); in.now.Before(t) {
				until = t
			}
		}
		if t := r.replaced.Add(in.minAge); t.After(in.now) && t.After(until) {
			until = t
		}
		if !until.IsZero() {
			if timerDue == nil || until.Before(*timerDue) {
				u := until
				timerDue = &u
			}
			continue
		}
		if coversProtected(in.protected, r.from, r.to) {
			protectedKept = true
			continue
		}
		prune[i] = true
	}
	for i := 0; i < n; i++ {
		if !prune[i] {
			continue
		}
		seg := pruneSegment{from: in.rows[i].from, firstAt: in.rows[i].versionAt}
		for ; i < n && prune[i] && (len(seg.rows) == 0 || in.rows[i].from == seg.to); i++ {
			r := in.rows[i]
			seg.rows = append(seg.rows, r)
			seg.to = r.to
			seg.lastAt = r.versionAt
			seg.bytes += r.size
			seg.parentID, seg.nameFold = r.parentID, r.nameFold
		}
		i-- // the loop's i++ moves to the row that ended the segment
		seg.changeCnt = len(seg.rows)
		p.segments = append(p.segments, seg)
	}
	if timerDue != nil {
		p.nextDue, p.reason = timerDue, queueTimer
	}
	if protectedKept {
		p.deferred = true
		t := in.now.Add(in.recheck)
		if p.nextDue == nil || t.Before(*p.nextDue) {
			p.nextDue, p.reason = &t, queueProtected
		}
	}
	return p
}

// maxRetentionDue caps a keep_days expiry. The parsers cap keep_days at
// merge.MaxKeepDays, but a rule stored before that cap can hold up to
// MaxInt32 days (year ~5.9 million), past PostgreSQL's timestamptz range
// (year 294276): written as retention_queue.due_at it would fail the batch
// on every run. Year 9999 is "never" for the job and fits the column.
var maxRetentionDue = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// keepDaysUntil is replaced + days days, saturated at maxRetentionDue.
// days >= 1. In UTC, so a day is 24 hours (no DST in a local zone pgx may
// return times in).
func keepDaysUntil(replaced time.Time, days int) time.Time {
	if t := replaced.UTC().AddDate(0, 0, days); t.Before(maxRetentionDue) {
		return t
	}
	return maxRetentionDue
}

// eligible: every version in [from, to) was under some retention rule of the
// rule set in force at it (6.13 step 2, second to last condition; Q5 says
// eligibility goes by the set of each version, the limits by the head set).
func eligible(sets []core.RetentionRuleSet, rel string, from, to int64) bool {
	// Rule set in force at from: largest source_seq <= from.
	i := sort.Search(len(sets), func(i int) bool { return sets[i].SourceSeq > from }) - 1
	if i < 0 {
		return false
	}
	for ; i < len(sets) && sets[i].SourceSeq < to; i++ {
		// git export skips the path only when the matched rule says
		// export: skip; a rule with another export mode (none yet) keeps
		// the content needed by the export.
		if r := retentionMatcher.Match(sets[i], rel); r == nil || r.Export != core.ExportSkip {
			return false
		}
	}
	return true
}

// coversProtected: some protected seq p has from <= p < to.
func coversProtected(protected []int64, from, to int64) bool {
	i := sort.Search(len(protected), func(i int) bool { return protected[i] >= from })
	return i < len(protected) && protected[i] < to
}
