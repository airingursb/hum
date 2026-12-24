package core

import (
	"context"
	"time"
)

// Hard delete of content (13.9, 13.11; POST /admin/purge:preview and POST
// /admin/purge, `hum admin purge`). A purge removes one content, named by
// its sha256 or by a path at a version, from every path, version, draft and
// level that names it: the objects are deleted, every blobs row of the hash
// gets purged_at (size and git sha1 stay), and a purges row records who,
// when, why and under which audit entry. The change log and both hash
// chains are not touched: changesets name content by hash only.
//
// After a purge:
//   - reads of a version that names the content answer 410 PURGED with the
//     time and the record number (PurgedDetails); batch reads mark the item
//     (FileResult.Purged), diffs mark the entry (DiffEntry.Purged). Trees,
//     history and changesets still list the hash: it is not the content.
//   - a write, merge, import or upload that would store or reference the
//     content again is refused with 410 PURGED (the design does not say
//     what to do; hum refuses and says why, see DECISIONS).
//   - git export of a changeset that needs the content fails with PURGED;
//     what was exported before is outside hum (PurgePlan.GitCommits).
//
// Content still at the head of main is not purged: CONTENT_IN_USE, with the
// paths (PurgePlan.Blocked). Change or delete those files on main first, so
// main never reads a hole. Other lines and drafts are not blocking; they
// read PURGED afterwards, and a draft that still holds the content cannot
// merge until the file is written again.
//
// Purger is implemented by pgcore; the HTTP layer takes it from its core
// when the core has it (like RetentionAdmin), and answers 503 otherwise.
type Purger interface {
	// PreviewPurge lists what a purge of t would touch, and changes
	// nothing. Admin only; the key's paths must cover "/" (content has no
	// repo: one hash can be under every repo) and its max level must reach
	// every level the content is stored at.
	PreviewPurge(ctx context.Context, c Caller, t PurgeTarget) (PurgePlan, error)

	// Purge purges t. Same access as PreviewPurge; Reason is required.
	// Purging content that is already purged returns its record with
	// Already set (and finishes the object step if a crash left it
	// unfinished). Writes one blob.purge audit entry and one blob.purged
	// event in the transaction that marks the rows.
	Purge(ctx context.Context, c Caller, req PurgeRequest) (PurgeResult, error)
}

// PurgeTarget names the content: Blob, or Path at Version (default "main";
// any version string ResolveVersion takes). Exactly one of the two forms.
type PurgeTarget struct {
	Blob    *Hash
	Path    string
	Version string
}

// PurgeRequest is POST /admin/purge.
type PurgeRequest struct {
	Target PurgeTarget
	// Reason is free text, 1 to MaxPurgeReason characters, kept in the
	// purges row and the audit entry. Not shown to readers.
	Reason string
	Idem   *Idempotency
}

// MaxPurgeReason caps PurgeRequest.Reason, in characters.
const MaxPurgeReason = 500

// PurgeListLimit caps each list in a PurgePlan; past it Truncated is set.
const PurgeListLimit = 1000

// PurgeRecord is one purges row.
type PurgeRecord struct {
	// ID is the audit_log id of the blob.purge entry: the record number
	// that reads answer with.
	ID        int64
	Blob      Hash
	Size      int64
	GitSHA1   SHA1
	PurgedAt  time.Time
	Principal string
	KeyID     string
	Reason    string
	// Done: every object hum can name for the hash was deleted. False only
	// between the two steps of a purge (or after a crash between them).
	Done   bool
	DoneAt *time.Time
}

// PurgeVersion is one interval of one line whose file has the content:
// Path holds it for versions [FromSeq, ToSeq); ToSeq 0 = still the head.
type PurgeVersion struct {
	Ref     string
	Path    string
	FromSeq int64
	ToSeq   int64
}

// PurgeDraftRef is one place a draft names the content. Where is
// "current" (the draft's file now), "base" (the base it was changed from),
// "revision" (an earlier revision), "conflict" (a side of an open
// conflict) or "upload" (an upload not yet attached).
type PurgeDraftRef struct {
	DraftID string
	State   DraftState
	Path    string // "" for an upload
	Rev     int
	Where   string
}

// PurgeGitCommit is a git commit git_map ties to a changeset that added or
// removed the content (Relation: imported, side commit, exported). hum
// cannot take content out of git history that left it; these are the
// commits to rewrite there (13.9).
type PurgeGitCommit struct {
	Repo     string
	GitSHA   SHA1
	Ref      string
	Seq      int64
	Relation GitRelation
}

// PurgePlan is what PreviewPurge found, and what Purge acted on.
type PurgePlan struct {
	Blob    Hash
	Size    int64
	GitSHA1 SHA1
	IsText  bool
	// Levels are the levels with a blobs row of the hash.
	Levels []Level
	// Purged is the existing record when the content is already purged.
	Purged *PurgeRecord
	// Blocked are paths at the head of main that hold the content. A purge
	// is refused (CONTENT_IN_USE) while any is left.
	Blocked []string
	// Versions, Drafts and GitCommits list where the content is named,
	// each at most PurgeListLimit (Truncated). Versions come from the
	// interval tables of every line, so versions removed by retention are
	// not listed (their content is gone already, or goes with the purge).
	Versions   []PurgeVersion
	Drafts     []PurgeDraftRef
	GitCommits []PurgeGitCommit
	// Uploads counts uploads (any draft, any state) of the content.
	Uploads int
	// Bundles are cold backup bundles (16.3) of the repos above, found in
	// object storage, that were written while the content was in history.
	// A purge deletes them: a bundle cannot be rewritten without the
	// content (13.9 asks to rebuild them; hum cannot).
	Bundles   []string
	Truncated bool
}

// PurgeResult is the reply of Purge.
type PurgeResult struct {
	Record PurgeRecord
	// Already: the content was purged before this request; nothing was
	// marked again (the object step may have been finished).
	Already bool
	Plan    PurgePlan
	Deleted PurgeDeleted
}

// PurgeDeleted is what the object step deleted in this call.
type PurgeDeleted struct {
	Objects  int      // object keys that existed and were deleted: blobs at every level, both compressions, staging uploads
	Versions int      // older object versions removed from versioned buckets
	Bundles  []string // bundle keys deleted
}

// PurgedDetails is the details object of 410 PURGED and the per-item mark
// in batch reads (FileResult.Purged). Path and Version are set when the
// read or write named a path; Blob always.
type PurgedDetails struct {
	Path     string
	Version  string
	Blob     Hash
	PurgedAt time.Time
	Record   int64 // audit_log id of the blob.purge entry
}

// ContentInUseDetails is the details object of CONTENT_IN_USE: the paths at
// the head of main that still hold the content (at most PurgeListLimit).
type ContentInUseDetails struct {
	Blob      Hash
	Paths     []string
	Truncated bool
}

// ObjectVersionDeleter is an optional extension of ObjectStore for buckets
// that keep old object versions: DeleteVersions removes every version and
// delete marker of key, and returns how many it removed. Purge uses it
// when the store has it, so a versioned bucket keeps no copy (13.9 step 3).
type ObjectVersionDeleter interface {
	DeleteVersions(ctx context.Context, key string) (int, error)
}

// EventBlobPurged is written in the transaction that marks content purged
// (15.2). Caches drop the hash. outbox.paths are the paths that named it,
// so delivery shows the event only to keys that can read one of them.
const EventBlobPurged EventType = "blob.purged"

// BlobPurgedData is the data of blob.purged. No content.
type BlobPurgedData struct {
	Blob           Hash
	Record         int64
	PurgedAt       time.Time
	Paths          []string // sorted, at most EventFilesLimit
	PathsTruncated bool
}
