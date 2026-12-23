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

	// Multipart uploads (7.3 step 2, D46): files above MaxUploadSize up to
	// MaxMultipartSize go from the client straight to the draft's staging
	// area in parts, over URLs core signs with the deployment's
	// MultipartStore; humd never carries the bytes. Same checks as Upload:
	// write on the path, draft owned by the caller and open. Without a
	// MultipartStore every call fails with UNAVAILABLE.
	//
	// Life of one upload (uploads.state):
	//   StartUpload    -> 1 receiving
	//   CompleteUpload -> 2 received (parts complete, joined in storage)
	//   background     -> 3 verified (VerifyUploads read it back), or
	//                     5 void with VoidReason (size or hash differ)
	//   WriteChanges   -> 4 attached (new_blob names the verified content)
	//   AbortUpload, ExpireUploads, draft closed -> 5 void
	// Only state 3 and 4 count as uploaded for CheckUploads and new_blob
	// (D41); WriteChanges naming content still in state 1 or 2 fails with
	// BLOB_MISSING and the entry carries the upload's id and state, so the
	// client knows to finish or wait instead of uploading again.

	// StartUpload begins a multipart upload (POST
	// /drafts/{id}/uploads:start). Size at most MaxUploadSize ->
	// INVALID_ARGUMENT (use the single PUT); above MaxMultipartSize ->
	// TOO_LARGE. When this draft already holds the same content verified,
	// returns that upload with AlreadyStaged set and starts nothing (200).
	// Otherwise creates the backend upload, records it in state 1 with
	// part_size and expires_at = now + MultipartUploadTTL, and returns the
	// plan (201). Each call starts a new upload; retries are deduplicated
	// by the idempotency key. A temporary draft of a POST /commit still in
	// flight -> FROZEN (D45), as for every other write into a draft; the
	// other upload methods need no check, since such a draft never has an
	// upload.
	StartUpload(ctx context.Context, c Caller, req StartUploadRequest) (UploadStatus, error)

	// SignUploadParts signs PUT URLs for the given part numbers (POST
	// /drafts/{id}/uploads/{upload}/sign; read-only, no idempotency key),
	// each valid for UploadPartURLLifetime. The upload must be receiving
	// and not past expires_at, otherwise INVALID_ARGUMENT with
	// *UploadStateDetails; part numbers outside 1..part_count ->
	// INVALID_ARGUMENT. A part may be signed again any number of times.
	SignUploadParts(ctx context.Context, c Caller, req SignUploadPartsRequest) ([]SignedPart, error)

	// CompleteUpload asks the backend which parts it holds, checks them
	// against the plan and joins them (POST
	// /drafts/{id}/uploads/{upload}/complete, answered 202): the upload
	// moves to 2 and the background job verifies it; poll GetUpload. Parts
	// missing -> BLOB_MISSING with UploadID and MissingParts, the upload
	// stays receiving; parts of the wrong size -> INVALID_ARGUMENT (send
	// them again). An upload already in 2, 3 or 4 is returned as it is; a
	// void one is INVALID_ARGUMENT with *UploadStateDetails.
	CompleteUpload(ctx context.Context, c Caller, draftID, uploadID string, idem *Idempotency) (UploadStatus, error)

	// GetUpload returns one upload of the draft (GET
	// /drafts/{id}/uploads/{upload}), made by the single PUT or by
	// multipart. Owner only, like the other upload calls.
	GetUpload(ctx context.Context, c Caller, draftID, uploadID string) (UploadStatus, error)

	// AbortUpload gives an upload up (DELETE /drafts/{id}/uploads/{upload}):
	// state 5 with VoidReason "aborted", the backend upload is aborted and
	// any staged object deleted. Already void: no change. Attached (4):
	// INVALID_ARGUMENT with *UploadStateDetails, the content belongs to a
	// revision now.
	AbortUpload(ctx context.Context, c Caller, draftID, uploadID string, idem *Idempotency) error

	// VerifyUploads is the background job that reads received uploads (state
	// 2) back once and checks size and SHA-256: 3 with git_sha1, is_text
	// and verified_at, expires_at moved to 7 days later like an upload made
	// by the PUT, or 5 with the reason and the object deleted. A read
	// that fails for any other reason leaves the upload in 2 for the next
	// run. Each upload is verified under the lease "upload-verify:<id>",
	// so several humd instances can run it. Does at most budget uploads;
	// done is true when none were left.
	VerifyUploads(ctx context.Context, now time.Time, budget int) (done bool, err error)

	// ExpireUploads is the background job that voids multipart uploads
	// still receiving past expires_at (VoidExpired), and receiving or
	// received ones of drafts that reached a terminal state
	// (VoidDraftClosed), aborting the backend upload and deleting any
	// staged object. Verified uploads that were never attached are left to
	// the garbage collection of v0.3. Returns how many it voided.
	ExpireUploads(ctx context.Context, now time.Time) (int, error)

	// StagingKeyLive tells internal/store's Reaper whether a staging key
	// still belongs to an upload in state 1 to 4 that is not past
	// expires_at; the Reaper leaves those alone and removes the rest.
	StagingKeyLive(ctx context.Context, key string) (bool, error)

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
	Page   Page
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
	// UploadID and State are set only in BLOB_MISSING details, when this
	// draft has an upload of the content that is not verified yet (state 1
	// or 2): finish it or wait, do not upload again. CheckUploads ignores
	// them.
	UploadID string
	State    int16
}

type UploadProbeResult struct {
	Path   string
	SHA256 Hash
	Need   bool // true = upload it
}

// Upload states (uploads.state, 6.5). UploadResult.State and
// UploadStatus.State hold one of them.
const (
	UploadReceiving int16 = 1 // multipart: parts being sent
	UploadReceived  int16 = 2 // multipart: parts joined, waiting for verification
	UploadVerified  int16 = 3 // size and hash checked; usable by new_blob
	UploadAttached  int16 = 4 // archived into blobs by a write
	UploadVoid      int16 = 5 // unusable; VoidReason says why
)

// UploadVoidReason is uploads.void_reason.
type UploadVoidReason string

const (
	VoidHashMismatch UploadVoidReason = "hash_mismatch" // read back, SHA-256 differs (HASH_MISMATCH)
	VoidTooShort     UploadVoidReason = "too_short"     // read back, fewer bytes than declared (HASH_MISMATCH)
	VoidTooLong      UploadVoidReason = "too_long"      // read back, more bytes than declared (HASH_MISMATCH)
	VoidAborted      UploadVoidReason = "aborted"       // AbortUpload
	VoidExpired      UploadVoidReason = "expired"       // not completed before expires_at
	VoidDraftClosed  UploadVoidReason = "draft_closed"  // the draft was merged, abandoned or expired
)

type StartUploadRequest struct {
	DraftID string
	Path    string // where the content will go; the caller needs write on it
	SHA256  Hash
	Size    int64 // MaxUploadSize < Size <= MaxMultipartSize
	Idem    *Idempotency
}

type SignUploadPartsRequest struct {
	DraftID  string
	UploadID string
	Parts    []int // 1-based part numbers, at most 100 per call
}

// UploadStatus is one upload as StartUpload, CompleteUpload and GetUpload
// return it (openapi schema Upload).
type UploadStatus struct {
	UploadResult
	// PartSize and PartCount are the multipart plan; 0 for an upload made
	// by the single PUT. Every part but the last is PartSize bytes.
	PartSize  int64
	PartCount int
	ExpiresAt time.Time
	// VerifiedAt is set from state 3 on.
	VerifiedAt *time.Time
	// VoidReason is set in state 5.
	VoidReason UploadVoidReason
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
