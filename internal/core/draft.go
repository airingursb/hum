package core

import (
	"context"
	"io"
	"time"
)

// Drafts covers opening a draft, uploading content, writing revisions,
// rebasing, resolving conflicts, scope changes and the draft lifecycle
// (sections 7.1-7.3, 7.5, 7.6, 7.9).
//
// Every mutating call CAS-es the draft row on rev (UPDATE ... WHERE rev =
// expected) and fails with REV_MISMATCH when another process got there first.
type Drafts interface {
	// OpenDraft opens a draft (POST /drafts, 7.2):
	//   1. paths must be covered by the key (PATH_FORBIDDEN) and every path
	//      must fall under a registered repo (INVALID_PATH, reason outside_repo);
	//   2. base: "" or "main" -> main head (the default, also in v0.2:
	//      DECISIONS D3, D44), "main@N" -> explicit; from v0.2 "main-green"
	//      -> the green line of the repo every declared path lies in
	//      (INVALID_ARGUMENT when they span repos) and "main-green/<repo>"
	//      -> that repo's green line (INVALID_ARGUMENT when a declared path
	//      is outside it); NOT_FOUND before that green line first moves.
	//      StackedOn -> stacked draft (7.6, max MaxStackDepth layers,
	//      base_seq copied from the draft below);
	//   3. writes drafts, draft_scopes, outbox draft.created, audit, idempotency;
	//   4. returns active-change hints for the declared paths (best effort).
	OpenDraft(ctx context.Context, c Caller, req OpenDraftRequest) (OpenDraftResult, error)

	// GetDraft returns state, revision, base, scope, changed files and
	// unresolved conflicts (GET /drafts/{id}). Readable by the owner and by
	// keys holding merge on all of the draft's paths.
	GetDraft(ctx context.Context, c Caller, draftID string) (Draft, error)

	// ListDrafts lists drafts, newest activity first (GET /drafts).
	ListDrafts(ctx context.Context, c Caller, req ListDraftsRequest) (DraftPage, error)

	// DraftDiff lists what a revision changed against its base or against an
	// earlier revision (GET /drafts/{id}/diff, Q6).
	DraftDiff(ctx context.Context, c Caller, req DraftDiffRequest) (DiffResult, error)

	// Conflicts returns the draft's unresolved conflicts (GET
	// /drafts/{id}/conflicts, from draft_conflicts).
	Conflicts(ctx context.Context, c Caller, draftID string) (*ConflictDetails, error)

	// CheckUploads tells which (path, hash) pairs still need an upload into
	// this draft's staging area (POST /drafts/{id}/uploads:check, 7.3 step 1).
	// The caller must hold write on every path. Only content uploaded and
	// verified in this draft counts as present; everything else answers
	// "upload", on every level (7.3, 13.5).
	CheckUploads(ctx context.Context, c Caller, draftID string, probes []UploadProbe) ([]UploadProbeResult, error)

	// Upload streams content into staging/l{level}/{draft}/{upload} (see
	// ObjectStore for the level) while computing
	// sha256, git sha1, text detection and zstd compression (PUT
	// /drafts/{id}/uploads/{sha256}). Hash mismatch -> HASH_MISMATCH and the
	// staged object is discarded. size must equal Content-Length and be <=
	// MaxUploadSize (TOO_LARGE). Content-addressed, so no idempotency key.
	Upload(ctx context.Context, c Caller, draftID string, sha256 Hash, size int64, body io.Reader) (UploadResult, error)

	// WriteChanges adds one revision (POST /drafts/{id}/changes, 7.3). Checks,
	// in order, all-or-nothing (a stacked draft first follows the draft below
	// in its own transaction, 7.6: that may add a follow_stack revision, which
	// expected_rev may predate, and may leave the draft conflicted without
	// failing the write): key and paths (PATH_FORBIDDEN), draft owner and
	// open (OP_FORBIDDEN / DRAFT_CLOSED), declared scope (OUT_OF_DRAFT_SCOPE),
	// path rules (INVALID_PATH, CASE_COLLISION, FILE_DIR_CONFLICT against the
	// draft view), expected_rev (REV_MISMATCH), base_blob per path (BASE_MISMATCH with the
	// current hash in details), unresolved conflicts (CONFLICT_UNRESOLVED unless
	// Resolve is set), content available (BLOB_MISSING).
	WriteChanges(ctx context.Context, c Caller, req WriteChangesRequest) (WriteChangesResult, error)

	// SetScope adds or removes declared paths (POST /drafts/{id}/scope, `hum
	// draft scope`). Counts as a write: re-checks the key and returns fresh
	// active-change hints. Removing a prefix that still covers changed files
	// fails with INVALID_ARGUMENT.
	SetScope(ctx context.Context, c Caller, req ScopeRequest) (ScopeResult, error)

	// Rebase moves the draft's base to a newer version (POST
	// /drafts/{id}/rebase, `hum sync`, 7.5). Files that merge cleanly get a new
	// base_blob and merged content; others are recorded in draft_conflicts and
	// the call returns *Error{Code: MERGE_CONFLICT} after committing the new
	// revision (the draft is now conflicted). A stacked draft takes no target:
	// it follows the draft below (7.6) and writes a follow_stack revision only
	// when a file changed.
	Rebase(ctx context.Context, c Caller, req RebaseRequest) (WriteChangesResult, error)

	// Resolve settles conflicts explicitly (POST /drafts/{id}/resolve, 7.5).
	// For each path base_blob becomes the conflict's target blob ("I have seen
	// the other side"), new content follows Take. Produces one revision.
	Resolve(ctx context.Context, c Caller, req ResolveRequest) (WriteChangesResult, error)

	// Abandon moves a non-terminal draft to abandoned (POST
	// /drafts/{id}/abandon). Owner, or admin for someone else's draft.
	Abandon(ctx context.Context, c Caller, draftID string, idem *Idempotency) (Draft, error)

	// Restore brings an abandoned or expired draft back to open within
	// DraftRestoreWindow (POST /drafts/{id}/restore). The base is unchanged.
	Restore(ctx context.Context, c Caller, draftID string, idem *Idempotency) (Draft, error)

	// ExpireDrafts is the background job that moves drafts past expires_at to
	// expired. Called by humd's scheduler under the lease "drafts:expire".
	ExpireDrafts(ctx context.Context, now time.Time) (int, error)
}

// DraftState mirrors drafts.state; API names in comments.
type DraftState int16

const (
	DraftOpen       DraftState = 1 // "open"
	DraftInReview   DraftState = 2 // "in_review" (reserved in v0.1)
	DraftMergeable  DraftState = 3 // "mergeable" (reserved in v0.1)
	DraftConflicted DraftState = 4 // "conflicted"
	DraftMerged     DraftState = 5 // "merged"
	DraftAbandoned  DraftState = 6 // "abandoned"
	DraftExpired    DraftState = 7 // "expired"
	DraftFolded     DraftState = 8 // "folded" (reserved: child drafts)
)

// BaseFrom mirrors drafts.base_from.
type BaseFrom int16

const (
	BaseMainHead BaseFrom = 1
	BaseGreen    BaseFrom = 2 // base "main-green", v0.2 (D44)
	BaseExplicit BaseFrom = 3
)

// RevisionKind mirrors draft_revisions.kind.
type RevisionKind int16

const (
	RevChanges     RevisionKind = 1
	RevRebase      RevisionKind = 2
	RevResolve     RevisionKind = 3
	RevFold        RevisionKind = 4 // reserved
	RevFollowStack RevisionKind = 5
	RevFork        RevisionKind = 6 // reserved
)

type OpenDraftRequest struct {
	Title     string
	Paths     []string // declared scope: files or directory prefixes ending with "/"
	Base      string   // "" | "main" | "main@N" | "main-green" | "main-green/<repo>" (v0.2); ignored when StackedOn is set
	StackedOn string   // d_... to stack on another draft (7.6)
	Ticket    string   // used only if the key carries no ticket
	Idem      *Idempotency
}

type OpenDraftResult struct {
	Draft  Draft
	Active []ActiveChange
}

type Draft struct {
	ID           string
	Kind         DraftKind // 0 is read as DraftNormal
	Ref          string
	State        DraftState
	Rev          int
	BaseSeq      int64
	BaseFrom     BaseFrom
	Requested    string // the base string the client asked for
	StackedOn    string
	StackedOnRev int
	Title        string
	Ticket       string
	Owner        string
	By           Provenance
	Paths        []string // declared scope
	Files        []DraftFile
	Conflicts    int // number of unresolved conflicts; details via Conflicts()
	MergedSeq    int64
	// MergedUnchanged: closed as merged without a changeset because every file
	// equalled main@MergedSeq (7.14, drafts.merged_unchanged).
	MergedUnchanged bool
	LastActiveAt    time.Time
	ExpiresAt       time.Time
	ClosedAt        *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type DraftFile struct {
	Path     string
	Op       FileOp // derived from base/new
	BaseBlob *Hash
	BaseMode Mode
	NewBlob  *Hash // nil = delete
	NewMode  Mode
	Rev      int
}

type ListDraftsRequest struct {
	Owner  string       // principal; "" = caller's own drafts
	States []DraftState // empty = non-terminal states
	Prefix string
	// Kind 0 lists normal drafts and the temporary drafts of POST /commit
	// that are neither merged nor abandoned; DraftNormal or DraftCommit
	// lists only that kind, in every state asked for (D45).
	Kind DraftKind
	Page Page
}

type DraftPage struct {
	Drafts     []Draft // Files omitted
	NextCursor string
}

type DraftDiffRequest struct {
	DraftID string
	Rev     int // 0 = current
	Against int // 0 = the base; N = revision N
}

type UploadProbe struct {
	Path   string
	SHA256 Hash
	Size   int64
}

type UploadProbeResult struct {
	Path   string
	SHA256 Hash
	Need   bool // true = upload it
}

type UploadResult struct {
	UploadID string
	SHA256   Hash
	Size     int64
	IsText   bool
	State    int16 // uploads.state; 3 = verified
	// AlreadyStaged is true when the same content was already verified in
	// this draft's staging area and nothing new was stored (9.2: 200, not
	// 201).
	AlreadyStaged bool
}

// Change is one entry of a write. Exactly one content source is set for
// add/modify: Content (<= InlineContentLimit), NewBlob (uploaded to this draft
// or already in blobs at the path's level), or CopyFrom.
type Change struct {
	Path     string
	Op       FileOp
	BaseBlob *Hash // required for modify/delete/chmod; nil for add
	Mode     Mode  // add/modify/chmod; 0 = keep current (default file for add)
	Content  []byte
	NewBlob  *Hash
	CopyFrom *CopySource
	Resolve  bool // this write settles a conflict on Path (7.5); equals take=content
}

type CopySource struct {
	Path    string
	Version string // caller must be able to read it
}

type WriteChangesRequest struct {
	DraftID     string
	ExpectedRev int
	Message     string
	Changes     []Change
	Idem        *Idempotency
}

type WriteChangesResult struct {
	DraftID string
	Rev     int
	State   DraftState
	Changed []DraftFile // normalised (NFC) paths as stored
	Active  []ActiveChange
	// AutoMerged lists files merged automatically by Rebase or by catching up
	// with a stacked parent.
	AutoMerged []AutoMergedFile
}

type ScopeRequest struct {
	DraftID     string
	ExpectedRev int
	Add         []string
	Remove      []string
	Idem        *Idempotency
}

type ScopeResult struct {
	DraftID string
	Rev     int // scope changes do not create a revision; returned for convenience
	Paths   []string
	Active  []ActiveChange
}

type RebaseRequest struct {
	DraftID     string
	ExpectedRev int
	To          string // "" | "main" | "main@N"; stacked drafts: "" or "draft/<below>"
	Idem        *Idempotency
}

// Take is how a conflict is resolved (7.5). Names follow base/target/draft,
// not ours/theirs (DECISIONS D9).
type Take string

const (
	TakeDraft   Take = "draft"   // keep the draft's content
	TakeTarget  Take = "target"  // take the other side; drops the draft's change on this path
	TakeContent Take = "content" // use the supplied content
)

type Resolution struct {
	Path     string
	Take     Take
	Content  []byte      // Take == content
	NewBlob  *Hash       // Take == content
	CopyFrom *CopySource // Take == content
}

type ResolveRequest struct {
	DraftID     string
	ExpectedRev int
	Resolutions []Resolution
	Idem        *Idempotency
}
