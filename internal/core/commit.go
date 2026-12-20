package core

import "context"

// Committer is POST /commit (design 7.8, D45, v0.2): open a temporary
// draft, write changes and merge it under one Idempotency-Key, for
// background programs that do not manage drafts.
type Committer interface {
	// Commit needs write and merge on every path of req.Changes (no new
	// op: the same key can already do the three steps). The temporary
	// draft (DraftCommit) has the changed paths as its scope, Message as
	// its title and Changes as its first revision, then merges as Merge
	// does: the result is the merge result, Unchanged included (7.14).
	//
	// Changes carry Content or CopyFrom; NewBlob is BLOB_MISSING, since
	// the temporary draft has no uploads (D41). BaseBlob is checked
	// against Base (default the line head); a mismatch is BASE_MISMATCH
	// and the temporary draft is abandoned.
	//
	// When the merge conflicts, the error is MERGE_CONFLICT whose
	// ConflictDetails carries DraftID and DraftState: DraftConflicted with
	// CommitKeepDraft, DraftAbandoned with CommitAbandon.
	//
	// One req.Idem maps to one temporary draft (drafts.commit_scope =
	// Idem.ScopeHash): a retry after a crash between the write and the
	// merge finds that draft and merges it once. Temporary drafts send no
	// draft.created or draft.revised; the audit log gets one "commit"
	// entry.
	Commit(ctx context.Context, c Caller, req CommitRequest) (CommitResult, error)
}

type CommitRequest struct {
	Ref        string // "" or "main" in v0.2
	Base       string // "" (line head) | "main" | "main@N": the version the caller read
	Message    string // changeset message and draft title; required
	Ticket     string // used only if the key carries no ticket
	OnConflict CommitOnConflict
	Changes    []Change // 1..1000, no NewBlob
	Idem       *Idempotency
}

// CommitOnConflict is what becomes of the temporary draft when its merge
// has conflicts.
type CommitOnConflict int16

const (
	CommitKeepDraft CommitOnConflict = 0 // "keep_draft", default: stays conflicted, 14 days
	CommitAbandon   CommitOnConflict = 1 // "abandon"
)

// CommitResult is the merge result plus the temporary draft's id.
type CommitResult struct {
	MergeResult
	DraftID string
}

// DraftKind mirrors drafts.kind.
type DraftKind int16

const (
	DraftNormal DraftKind = 1 // "draft": POST /drafts
	DraftCommit DraftKind = 2 // "commit": the temporary draft of POST /commit
)
