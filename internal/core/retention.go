package core

import (
	"context"
	"errors"
	"time"
)

// Retention: "keep only the latest versions of some paths" (6.13, added
// 2026-12-18). Configured per repo in the retention: section of
// /<repo>/.hum/merge.yaml, next to the merge rules (rules:). The two sections
// match independently: a path can be append-merged and retention-limited.
//
// v0.1 scope (7.13, 19.4):
//   - parse and validate the section when a draft touching .hum/merge.yaml is
//     merged; compile it into retention_rule_sets / retention_rules in the
//     merge transaction (same step as merge_rules)
//   - GET /retention (Reader.Retention)
//   - git export skips paths whose rule has ExportSkip at that version (12.11,
//     Bridge.RetentionRulesAt)
//
// v0.2 adds the prune job (RetentionJobs, run by humd when HUM_RETENTION=on;
// off by default), its admin surface (RetentionAdmin), pruned_ranges rows,
// blobs.reclaim_after / reclaimed_at, 410 VERSION_PRUNED and the pruned marks
// on reads, and the retention.pruned event (D42). The read types already
// carried the pruned shapes in v0.1, so read responses keep their shape.
//
// Example (paths made up):
//
//	retention:
//	  - paths: ["topics/*/state/**"]
//	    keep_versions: 20   # latest 20 versions of each file
//	    keep_days: 7        # and every version replaced in the last 7 days
//	  - paths: ["topics/*/owners.json"]
//	    keep_versions: 5
//	  # export: skip       # default and only value for now
//	  # unmatched paths keep every version

// HumConfigFile is the repo-relative path of the merge and retention config.
const HumConfigFile = ".hum/merge.yaml"

// RetentionExport mirrors retention_rules.export_mode.
type RetentionExport int16

const (
	ExportSkip RetentionExport = 1 // not exported to git (12.11); the only value for now
)

// RetentionRule is one entry of the retention: section, compiled. Of the
// rules matching a path, the one with the lowest Ord wins. At least one of KeepVersions / KeepDays is set (> 0); a version
// is kept if either keeps it. Whether a missing one gets a default is open
// (DECISIONS D27); the compiler applies whatever is decided, the table stores
// the effective values.
type RetentionRule struct {
	Ord          int
	Pattern      string // relative to the repo root; * and **
	KeepVersions int    // 0 = no count limit
	KeepDays     int    // 0 = no age limit
	Export       RetentionExport
	Line         int // line in .hum/merge.yaml, for error details
}

// RetentionRuleSet is the set in force from main@SourceSeq on (one
// retention_rule_sets row plus its rules). An empty Rules slice means the
// section was removed: every version is kept again.
type RetentionRuleSet struct {
	Repo      string
	SourceSeq int64
	Rules     []RetentionRule
	CreatedAt time.Time
}

// Match returns the rule with the lowest Ord among those matching a
// repo-relative path, or nil. Glob semantics are those of merge rules: a
// trailing "**" matches one or more segments, never zero (6.13). The prune
// job, GET /retention and git export all use merge.RetentionMatcher, so the
// three agree on which rule a path falls under (D42).
type RetentionMatcher interface {
	Match(set RetentionRuleSet, repoRelPath string) *RetentionRule
}

// HumConfig is the parsed content of /<repo>/.hum/merge.yaml.
type HumConfig struct {
	MergeRules []MergeRule
	Retention  []RetentionRule
}

// HumConfigParser parses .hum/merge.yaml. Errors are *Error with code
// INVALID_ARGUMENT and details *ConfigInvalidDetails (which line, which field), so a
// merge carrying a broken file is rejected with 400 (6.13). Pure function;
// called by Merger inside step 4 when the draft touches HumConfigFile.
type HumConfigParser interface {
	Parse(repo string, data []byte) (HumConfig, error)
}

// RetentionInfo answers GET /retention?path=&ref= (`hum retention show`).
// Callers that cannot read the path get NOT_FOUND, as for reads (13.11).
type RetentionInfo struct {
	Path string
	// Keep is "all" when no rule matches (the API then returns {"keep":"all"}),
	// otherwise "limited".
	Keep string
	Repo string
	Rule *RetentionRule
	// RuleSetSeq is the main seq from which this rule set applies.
	RuleSetSeq int64
	// OldestKept is the oldest version still readable for this path: the
	// smallest path_versions.from_seq on main ("main@N"). Before any prune it
	// is the path's first version.
	OldestKept string
	// PrunedRanges / PrunedChanges summarise pruned_ranges for the path: the
	// row count and the sum of change_count.
	PrunedRanges  int
	PrunedChanges int64
}

// PrunedRange is one pruned_ranges row as shown to callers (8.6).
type PrunedRange struct {
	From    string // "main@1003"
	To      string // "main@1388", exclusive
	Changes int
	FirstAt time.Time
	LastAt  time.Time
}

// RetentionRuleRef names the rule that allowed a prune, for error details.
type RetentionRuleRef struct {
	Repo         string // "/kb/"
	Pattern      string
	KeepVersions int
	KeepDays     int
}

// RetentionJobs is the v0.2 prune job (6.13 steps 1-4, D42). Only humd's
// retention loop calls it, on the concrete service type: it is not part of
// Service nor of the API's core interface (D42 says why). There is no Caller:
// the retention.prune audit entry and the retention.pruned event carry the
// system principal app:humd. Every SQL comparison with the current time
// (lease until, queue due_at, retention_hold_until, reclaim_after, the
// minimum age, keep_days, the draft restore window) uses run.Now, never the
// database clock, so tests can inject a clock.
//
// Every method runs in one transaction whose first statement renews lease
// "retention-prune" for run.Holder (until = run.Now + run.LeaseTTL) and
// checks that exactly one row changed; otherwise it rolls back and returns
// ErrRetentionLeaseLost.
type RetentionJobs interface {
	// EnqueueRetention fills retention_queue: paths of main changesets after
	// retention_progress.last_seq (at most maxSeqs seqs) that match the rule
	// set in force at their seq, and, after a rule set change, every file
	// path of the repo that matches the newest rule set (at most
	// RetentionSweepPaths per call; the cursor is kept in
	// retention_progress).
	EnqueueRetention(ctx context.Context, run RetentionRun, maxSeqs int) (EnqueueReport, error)

	// PruneBatch handles up to limit due queue rows of one repo: deletes the
	// closed path_versions rows no rule keeps, writes or extends
	// pruned_ranges, sets blobs.reclaim_after, and re-queues each path for
	// when its next kept version expires. When the batch deleted rows
	// (Rows > 0) it writes one retention.prune audit entry and one
	// retention.pruned event, both with principal app:humd; a batch that
	// deleted nothing writes neither. A repo on hold returns Held=true and
	// changes nothing.
	PruneBatch(ctx context.Context, run RetentionRun, repo string, limit int) (PruneReport, error)

	// ReclaimBlobs takes up to limit blobs whose reclaim_after has passed,
	// re-checks references under a row lock (path_versions on any ref; open
	// drafts, and drafts abandoned or expired within the restore window;
	// their live uploads) and deletes the unreferenced objects inside the
	// transaction. While any repo is on hold it does nothing and returns
	// SkippedHeld=true.
	ReclaimBlobs(ctx context.Context, run RetentionRun, limit int) (ReclaimReport, error)

	// RetentionRepos lists repos that have due queue rows and no hold at
	// run.Now, in a stable order.
	RetentionRepos(ctx context.Context, run RetentionRun) ([]string, error)
}

// RetentionRun is what every RetentionJobs call runs under.
type RetentionRun struct {
	Holder   string        // lease holder (instance id), renewed and checked in each transaction
	Now      time.Time     // the current time for this call; all time comparisons use it
	LeaseTTL time.Duration // lease until = Now + LeaseTTL
}

// ErrRetentionLeaseLost: the retention-prune lease is no longer held by
// RetentionRun.Holder (another instance took it over). The call changed
// nothing; the loop stops this round. It is a plain sentinel, not a *Error:
// only RetentionJobs returns it, only humd's loop sees it (errors.Is), and it
// never reaches the API.
var ErrRetentionLeaseLost = errors.New("core: retention-prune lease lost")

// EnqueueReport says what one EnqueueRetention call looked at.
type EnqueueReport struct {
	Changesets int   // main changesets read for the incremental pass
	Paths      int   // queue rows inserted or moved earlier
	SweptPaths int   // paths read by the rule change sweep
	LastSeq    int64 // retention_progress.last_seq after the call (highest over repos)
}

// PruneReport says what one PruneBatch call did.
type PruneReport struct {
	Repo       string
	Paths      int   // paths whose rows were pruned
	Rows       int   // path_versions rows deleted
	Ranges     int   // pruned_ranges rows written or extended
	Bytes      int64 // size of the deleted rows' content
	RuleSetSeq int64 // rule set at the head of main, which set the limits
	ListSHA256 Hash  // sha256 of the pruned interval list, written to audit
	Held       bool  // the repo is on hold; nothing was done
	Deferred   int   // paths with rows kept only because they cover a protected version
	Requeued   int   // paths given a later due_at
	Drained    bool  // no due queue rows left for the repo
}

// ReclaimReport says what one ReclaimBlobs call did.
type ReclaimReport struct {
	Deleted     int   // objects deleted, reclaimed_at set
	Kept        int   // still referenced at its level, or the last copy another level needs; reclaim_after cleared
	Bytes       int64 // size of the deleted objects
	Failed      int   // object delete failed; the row is left for the next round
	SkippedHeld bool  // some repo is on hold; the whole step was skipped
}

// RetentionAdmin is the admin surface of the prune job: GET /admin/retention,
// POST /admin/retention:hold and POST /admin/retention:release (`hum
// retention status|hold|release`). Every method requires op admin
// (OP_FORBIDDEN otherwise) and key paths covering the whole repo root
// /<repo>/ (PATH_FORBIDDEN otherwise), as POST /exports and POST /imports
// do; an unknown repo is NOT_FOUND. The scope is checked before the repo is
// looked up, so a key that does not cover /<repo>/ gets the same
// PATH_FORBIDDEN whether or not the repo exists. Times are compared with
// the service clock.
type RetentionAdmin interface {
	// RetentionStatus reports the prune job's progress for one repo.
	RetentionStatus(ctx context.Context, c Caller, repo string) (RetentionStatus, error)

	// HoldRetention stops pruning the repo until req.Until
	// (repos.retention_hold_until, hold_reason), used during a migration
	// rollback window or while a wrong rule is fixed. Side effect on the
	// whole deployment: while any repo is on hold, ReclaimBlobs deletes no
	// object for any repo (ReclaimHeld, Q15); deletion is only postponed,
	// nothing is lost. Until must be later than now, else INVALID_ARGUMENT.
	// It returns once no prune or reclaim transaction is in flight. Writes
	// one retention.hold audit entry. Holding a held repo replaces Until and
	// Reason.
	HoldRetention(ctx context.Context, c Caller, req RetentionHoldRequest) (RetentionStatus, error)

	// ReleaseRetention clears the hold (retention_hold_until = NULL). Writes
	// one retention.release audit entry; releasing a repo with no hold
	// succeeds and changes nothing.
	ReleaseRetention(ctx context.Context, c Caller, req RetentionReleaseRequest) (RetentionStatus, error)
}

// RetentionStatus is one repo's prune job state.
type RetentionStatus struct {
	Repo string // "/kb/"
	// Enabled is the deployment switch HUM_RETENTION (default off, D42).
	// When false nothing is pruned or reclaimed; the counts below still show
	// what would be.
	Enabled    bool
	HoldUntil  *time.Time // nil when not on hold, or the hold has passed
	HoldReason string
	// ReclaimHeld: object deletion is paused for every repo because some
	// repo (this one or another) is on hold (D42, Q15).
	ReclaimHeld bool
	LastSeq     int64 // retention_progress.last_seq of this repo
	QueueDue    int64 // this repo's queue rows due now
	QueueTotal  int64 // all of this repo's queue rows
	// PrunedRanges / PrunedChanges sum pruned_ranges for the repo.
	PrunedRanges  int64
	PrunedChanges int64
	// The three blob counts are for the whole deployment, all repos
	// together: blobs record no repo and pruned_ranges no content hash, so
	// they cannot be split by repo (the same reason Q15 skips the whole
	// reclaim step during a hold, D42). Every repo's status shows the same
	// values.
	ReclaimPending      int64 // all repos: blobs with reclaim_after set and reclaimed_at NULL
	ReclaimPendingBytes int64 // all repos: their size
	Reclaimed           int64 // all repos: blobs with reclaimed_at set
}

// RetentionHoldRequest is POST /admin/retention:hold.
type RetentionHoldRequest struct {
	Repo   string    // repo name, as in POST /repos
	Until  time.Time // must be later than now
	Reason string    // free text, at most 500 characters
	Idem   *Idempotency
}

// RetentionReleaseRequest is POST /admin/retention:release.
type RetentionReleaseRequest struct {
	Repo string
	Idem *Idempotency
}

// Retention initial values (6.13, s23 row 28, D26, D42). Suggested,
// deployment-tunable.
const (
	RetentionMinAge       = 24 * time.Hour     // HUM_RETENTION_MIN_AGE: never prune a version replaced less than this ago
	RetentionGracePeriod  = 7 * 24 * time.Hour // HUM_RETENTION_GRACE: interval rows deleted -> object deleted
	RetentionBatchPaths   = 500                // paths per PruneBatch
	RetentionLeaseTTL     = 2 * time.Minute    // lease retention-prune
	RetentionTick         = time.Minute        // how often the loop wakes up
	RetentionEnqueueSeqs  = 5000               // changesets per EnqueueRetention
	RetentionSweepPaths   = 10000              // paths per rule change sweep call
	RetentionReclaimBatch = 1000               // blobs per ReclaimBlobs
	RetentionDeferRecheck = 24 * time.Hour     // re-check of paths kept for a protected version
)
