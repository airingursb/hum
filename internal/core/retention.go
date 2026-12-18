package core

import (
	"context"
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
// Not in v0.1 (v0.2): the prune job, pruned_ranges rows, 410 VERSION_PRUNED on
// reads, blobs.reclaim_after / reclaimed_at. The read types below already carry
// the pruned shapes so the API does not change when the job ships.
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

// RetentionRule is one entry of the retention: section, compiled. First match
// by Ord wins. At least one of KeepVersions / KeepDays is set (> 0); a version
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

// Match returns the first rule matching a repo-relative path, or nil.
// Implementations must use the same glob semantics as merge rules.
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
	// OldestKept is the oldest version still readable for this path; before
	// any prune (always in v0.1) it is the path's first version.
	OldestKept string
	// PrunedRanges / PrunedChanges summarise pruned_ranges for the path
	// (always 0 in v0.1).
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

// RetentionAdmin is reserved for the v0.2 prune job (6.13 steps 1-4). It is
// declared so the storage layer can plan for it; v0.1 servers do not run it.
type RetentionAdmin interface {
	// PruneBatch prunes up to limit candidate paths of a repo in one
	// transaction under lease "retention-prune" and returns what it did.
	PruneBatch(ctx context.Context, repo string, limit int) (PruneReport, error)
	// ReclaimBlobs deletes objects whose reclaim_after has passed and that are
	// no longer referenced (path_versions via pv_blob, draft tables, uploads).
	ReclaimBlobs(ctx context.Context, limit int) (ReclaimReport, error)
}

type PruneReport struct {
	Paths      int
	Rows       int
	Bytes      int64
	RuleSetSeq int64
	ListSHA256 Hash // sha256 of the pruned interval list, written to audit
}

type ReclaimReport struct {
	Deleted int
	Kept    int // still referenced; reclaim_after cleared
}

// Retention initial values (6.13, s23 row 28). Suggested, deployment-tunable.
const (
	RetentionMinAge      = 24 * time.Hour     // HUM_RETENTION_MIN_AGE: never prune a version replaced less than this ago
	RetentionGracePeriod = 7 * 24 * time.Hour // interval rows deleted -> object deleted
	RetentionBatchPaths  = 500
)
