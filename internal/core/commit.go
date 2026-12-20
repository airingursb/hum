package core

import "context"

// Committer is direct commit for background programs (POST /commit, 7.8,
// #84): one request opens a temporary draft (DraftCommit), writes the
// changes and merges it, under one Idempotency-Key.
//
// Rules (v0.2, DECISIONS D44):
//   - The key needs write and merge (MERGE_NOT_ALLOWED without merge, before
//     anything is created) and write on every path. v0.2 has no review rules;
//     "may skip review" (14.1) is "has write and merge" until v0.5.
//   - Content: inline (Change.Content, <= InlineContentLimit) or CopyFrom.
//     NewBlob is 400 INVALID_ARGUMENT: the temporary draft does not exist
//     before the request, so nothing can have been uploaded to it, and
//     new_blob only accepts content uploaded to the draft (D41). Large files
//     go through open draft, upload, write, merge.
//   - The temporary draft: kind DraftCommit, title = Message, declared scope
//     = the paths of Changes, base = Base. It sends no draft.created or
//     draft.revised. Success sends changeset.merged only; unchanged content
//     (7.14, D29) sends draft.state_changed only; a conflict sends
//     draft.conflict only. One audit row, action "commit".
//   - Changes that do not apply to Base (BASE_MISMATCH, BLOB_MISSING, path
//     rules, ...) abandon the temporary draft; the error is final.
//   - A merge conflict answers MERGE_CONFLICT with *ConflictDetails whose
//     DraftState is DraftConflicted (OnConflict keep_draft: the draft stays
//     for hum sync / resolve / submit, expiring as usual) or DraftAbandoned.
//
// Crash safety (D44): the three steps are separate transactions. The draft
// row records Idem.ScopeHash (drafts.commit_scope, unique for kind 2), so a
// retry with the same key after a crash finds the same temporary draft: it
// skips the steps already done and the line moves at most once. Only the
// last step stores the idempotent result. The draft holds the scope only
// while the commit is in flight: merged, unchanged, conflicted, abandoned
// and expired clear it, and a request that reuses the key with another body
// (after the record expired or was released) abandons the in-flight draft
// and opens a new one. A second attempt racing on the same draft (lease
// taken over) answers IDEM_IN_PROGRESS and leaves the draft alone. While in
// flight the draft is not listed, not an active change and sends no event.
type Committer interface {
	Commit(ctx context.Context, c Caller, req CommitRequest) (CommitResult, error)
}

// OnConflict is what POST /commit does with its temporary draft when the
// merge conflicts.
type OnConflict string

const (
	OnConflictKeepDraft OnConflict = "keep_draft" // default: the draft stays conflicted
	OnConflictAbandon   OnConflict = "abandon"    // the draft is abandoned (restorable as usual)
)

// CommitRequest is the body of POST /commit. Provenance comes from the
// Caller; on_behalf_of (7.8) needs the reserved act_for op and is not
// accepted in v0.2.
type CommitRequest struct {
	Ref        string     // "" or "main" (v0.2 commits only to main)
	Base       string     // "" | "main" -> main head; "main@N" -> explicit
	Message    string     // changeset message; also the temporary draft's title
	Ticket     string     // used only if the key carries no ticket
	OnConflict OnConflict // "" = OnConflictKeepDraft
	Changes    []Change   // like POST /drafts/{id}/changes; no NewBlob, no Resolve
	Idem       *Idempotency
}

// CommitResult is the 200 body of POST /commit: the merge result plus the
// temporary draft's id. Unchanged follows 7.14.
type CommitResult struct {
	MergeResult
	DraftID string
}
