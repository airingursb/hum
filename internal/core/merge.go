package core

import "context"

// Merger merges a draft into its line (POST /drafts/{id}/merge, `hum submit`,
// MCP hum_submit). Algorithm: section 7.4.
//
//	0  idempotency replay is handled before core by internal/api
//	1  precheck without locks: rev matches (REV_MISMATCH), not a child draft,
//	   not stacked on an unmerged draft (STACK_NOT_READY), no unresolved
//	   conflicts (CONFLICT_UNRESOLVED), key has merge (MERGE_NOT_ALLOWED) and
//	   write on every path (PATH_FORBIDDEN), line not frozen (FROZEN); a draft
//	   that changes the retention: section of .hum/merge.yaml needs admin in
//	   v0.1 (stand-in for human_only review, 6.13): OP_FORBIDDEN, need admin
//	2  register new paths/dirs in paths outside the transaction
//	3  read refs head h, CAS counter v, head hash
//	4  per file: cur == base -> take mine; cur == mine -> drop; else merge by
//	   the path's strategy (text/diff3, append, none); compare content hash and
//	   mode separately
//	5  name check on the post-merge view (CASE_COLLISION, FILE_DIR_CONFLICT)
//	6  any conflict -> draft becomes conflicted, draft_conflicts written,
//	   draft.conflict event, return *Error{MERGE_CONFLICT, *ConflictDetails}
//	7a nothing left after step 4 (every file equals main@h): no changeset, the
//	   line does not move; close the draft as merged with merged_seq = h and
//	   merged_unchanged = true, store the idempotent result, audit result
//	   "unchanged", event draft.state_changed (not changeset.merged); return
//	   MergeResult{Seq: h, Unchanged: true} with 200 (7.4 step 7a, 7.14)
//	7  (later) auto-merge review / secret re-scan
//	8  store merged blobs (content-addressed)
//	9  build changeset seq = h+1 and its chain hash
//	10 tx: CAS refs.version; on 0 rows retry from 3 re-deciding only paths
//	   touched in (h, h2] (Q5), at most MergeCASAttempts, then REF_MOVED
//	11 after commit: pg_notify, webhooks, export (outside core)
//
// The transaction also: closes/opens path_versions and dir_versions intervals,
// writes changeset(_files), marks the draft merged (CAS on rev), re-bases
// drafts stacked on this one, recompiles merge_rules and retention_rules (+ a
// retention_rule_sets row) when .hum/merge.yaml changed (a broken file is
// INVALID_ARGUMENT with *ConfigInvalidDetails, checked in step 4), writes outbox changeset.merged, the idempotent result, and the
// audit row last (it locks audit_chain_head).
type Merger interface {
	Merge(ctx context.Context, c Caller, req MergeRequest) (MergeResult, error)
}

type MergeRequest struct {
	DraftID string
	Rev     int // must equal the draft's current rev
	Idem    *Idempotency
}

// MergeResult is the 200 body of a merge. Unchanged = true means every file
// already equalled the line head: Seq is that head (not head+1), ChangesetHash
// is zero and no changeset exists (7.14). Unchanged is a final result like any
// other and replays the same way.
type MergeResult struct {
	Ref           string
	Seq           int64
	Unchanged     bool
	ChangesetHash Hash // zero when Unchanged
	AutoMerged    []AutoMergedFile
	Dropped       []string // paths removed because both sides ended up identical (all of them when Unchanged)
	Attempts      int      // CAS attempts used (1..MergeCASAttempts)
}

// AutoMergedFile is a file whose merged content no one has read yet.
type AutoMergedFile struct {
	Path     string
	WithSeq  int64    // newest target version merged with (main seq); 0 for drafts
	WithRef  string   // "main@1235" or "draft/d_x@r5"
	Strategy Strategy // text | append
}

// Strategy mirrors merge_rules.strategy (7.5).
type Strategy int16

const (
	StrategyText       Strategy = 1 // line-based diff3, default; golden cases from CarterT27/scion
	StrategyAppend     Strategy = 2 // both sides only appended: base + X + Y
	StrategyRegenerate Strategy = 3 // reserved
	StrategyJSON       Strategy = 4 // reserved
	StrategyAST        Strategy = 5 // reserved
	StrategyNone       Strategy = 6 // both changed = conflict (binary default)
)

// MergeRule is one compiled line of <repo>/.hum/merge.yaml.
type MergeRule struct {
	Pattern        string // relative to the repo root, supports * and **
	Strategy       Strategy
	AllowAutoMerge bool // reserved; always true in v0.1
}

// FileMerger is the pure three-way merge used by Merge, Rebase and stacked
// follow-ups. Lives in internal/merge; declared here so core can be tested
// with a fake. Must be deterministic.
type FileMerger interface {
	// Merge3 merges base->target and base->draft. ok=false means conflict;
	// hunks then describe the overlapping regions (line numbers 1-based,
	// inclusive).
	Merge3(strategy Strategy, base, target, draft []byte) (merged []byte, ok bool, hunks []Hunk, err error)
}

// ConflictKind mirrors draft_conflicts.kind; API names in comments (7.5).
type ConflictKind int16

const (
	ConflictBothModified    ConflictKind = 1 // "both_modified"
	ConflictModifyDelete    ConflictKind = 2 // "modify_delete"
	ConflictAddAdd          ConflictKind = 3 // "add_add"
	ConflictBinary          ConflictKind = 4 // "binary"
	ConflictMode            ConflictKind = 5 // "mode"
	ConflictRegenerate      ConflictKind = 6 // "regenerate" (reserved)
	ConflictCaseCollision   ConflictKind = 7 // "case_collision"
	ConflictFileDir         ConflictKind = 8 // "file_dir"
	ConflictStackParentGone ConflictKind = 9 // "stack_parent_gone"
)

// ConflictDetails is error.details for MERGE_CONFLICT and the body of GET
// /drafts/{id}/conflicts. The draft has already been moved to conflicted and
// the rows are in draft_conflicts when this is returned.
type ConflictDetails struct {
	DraftID   string
	Rev       int
	BaseSeq   int64
	Against   string // "main@1042" or "draft/d_x@r5"
	Conflicts []Conflict
	// DraftState is set only by POST /commit (Committer): DraftConflicted
	// when the temporary draft was kept, DraftAbandoned when on_conflict was
	// abandon. Zero elsewhere (omitted on the wire).
	DraftState DraftState
}

// Conflict is structured, never conflict markers (7.5). base = common
// ancestor, target = the side being merged into, draft = the draft itself.
type Conflict struct {
	Path          string
	Kind          ConflictKind
	Strategy      Strategy
	Base          *Hash // nil = absent on that side
	Target        *Hash
	Draft         *Hash
	TargetChanges []TargetChange // who changed the target side since the base
	Hunks         []Hunk         // text conflicts only
	OtherPath     string         // case_collision / file_dir
	Command       string         // regenerate (reserved)
	Resolve       []Take         // allowed resolutions for this conflict
}

// TargetChange is provenance of a target-side change since the draft's base.
type TargetChange struct {
	Seq          int64
	Author       string
	AgentSession string
	DraftID      string
	Ticket       string
}

// Hunk is one overlapping region. Text is omitted (Truncated = true) when it
// exceeds the inline limit; agents then read by line range (8.1).
type Hunk struct {
	BaseLines   LineRange
	TargetLines LineRange
	DraftLines  LineRange
	Base        string
	Target      string
	Draft       string
	Truncated   bool
}
