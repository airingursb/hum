package core

import (
	"context"
	"crypto/sha256"
	"errors"
	"sort"
	"time"
)

// Verification evidence and the green line (6.3, 6.6, 7.10, 14.6, 14.7,
// v0.2, DECISIONS D44). This file declares types and interfaces only; the
// implementation (pgcore, the green-advance loop in humd, the handlers in
// internal/api) comes in later issues. None of the interfaces here is part
// of Service, for the same reason as RetentionAdmin (D42): Service is what
// pgcore must implement in full, and a contract that only adds interfaces
// must not break its build.

// PointerMainGreen is the name of a repo's green line: the newest main
// version on which every required green check of that repo passed (7.10).
// Every repo has its own (pointers is keyed by repo and name, D44 decision
// 2): a red check in one repo does not hold back the others. It is a
// pointers row, not a line, and only moves forward.
const PointerMainGreen = "main-green"

// GreenVersionPrefix starts the version string naming one repo's green
// line: "main-green/<repo>" (like "legacy/<repo>"). Plain "main-green" is
// accepted only where a path names the repo (Reader.ResolveVersion).
const GreenVersionPrefix = PointerMainGreen + "/"

// HumReviewFile is the repo-relative path of the review config (14.2). In
// v0.2 only its green_checks section is read, by the green-advance job; the
// rest of the file (reviewers, require_attestations, pre_merge_checks) is
// later.
const HumReviewFile = ".hum/review.yaml"

// AttestSubject mirrors attestations.subject_kind.
type AttestSubject int16

const (
	AttestDraftRev  AttestSubject = 1 // a draft revision, on its base
	AttestRefSeq    AttestSubject = 2 // a version of a line (main in v0.2)
	AttestMergeView AttestSubject = 3 // reserved: a draft revision merged onto main@N (14.8 step 3)
)

// AttestStatus mirrors attestations.status. The API uses the strings pass,
// fail, error, skipped.
type AttestStatus int16

const (
	AttestPass    AttestStatus = 1
	AttestFail    AttestStatus = 2
	AttestError   AttestStatus = 3 // the check itself did not run to a result
	AttestSkipped AttestStatus = 4
)

// Limits on a reported attestation. Initial values (D26 style); requests
// beyond them are INVALID_ARGUMENT.
const (
	AttestCheckNameMax = 100 // bytes of check_name
	AttestWatchMax     = 100 // entries of watch_prefixes
	AttestSummaryMax   = 200 // characters of summary
	AttestURLMax       = 2048
)

// Attestation is one attestations row as shown to callers.
type Attestation struct {
	ID       string // at_ + ULID
	Subject  AttestSubject
	Repo     string // name (not prefix) of the repo every Watch entry lies in; only its green line uses the row
	DraftID  string // "" for AttestRefSeq
	DraftRev int    // 0 for AttestRefSeq
	Ref      string // "main"
	BaseSeq  int64  // draft: the revision's base; ref: the checked version
	Check    string
	Watch    []string // absolute paths or prefixes ending with "/"
	Status   AttestStatus
	ViewHash *Hash // nil when the reporter gave none
	Reporter string
	KeyID    string
	// SelfReported is set by the server from the key kind: person and
	// session keys report self-run checks (true); service and build keys
	// are CI (false). Never taken from the request (13.1 provenance rule).
	SelfReported bool
	URL          string
	Summary      string
	CreatedAt    time.Time
	// Current is computed, not stored: for draft evidence, DraftRev is the
	// draft's current revision and the draft is not closed. Evidence on an
	// older revision stays listed with Current = false and counts for
	// nothing (14.6 "失效"; 20 v0.2 acceptance). Always true for AttestRefSeq.
	Current bool
}

// ViewFile is one file under a check's Watch: its absolute path and the
// sha256 of its content.
type ViewFile struct {
	Path string
	Blob Hash
}

// ViewHashOf is the view_hash of a set of files (14.6, D44 decision 4): the
// files are sorted by the bytes of their absolute paths; each is encoded as
// its path in UTF-8, one 0x00 byte and its 32-byte content hash; the
// encodings are concatenated and hashed with SHA-256. Only files count:
// directories, and paths absent from the checked content, add nothing. An
// empty set hashes the empty input. The input slice is not modified.
func ViewHashOf(files []ViewFile) Hash {
	sorted := append([]ViewFile(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	h := sha256.New()
	for _, f := range sorted {
		h.Write([]byte(f.Path))
		h.Write([]byte{0})
		h.Write(f.Blob[:])
	}
	var out Hash
	h.Sum(out[:0])
	return out
}

// AttestDraftRequest is POST /drafts/{id}/attestations (9.2, 14.8 step 2).
type AttestDraftRequest struct {
	DraftID string
	// Rev is the revision the check ran on. Required: CI may finish after
	// the draft got a newer revision, and the evidence must stay bound to
	// what was checked. A revision the draft does not have is NOT_FOUND.
	Rev    int
	Check  string
	Status AttestStatus
	// Watch entries must all lie in one repo, which becomes the row's
	// Repo; entries in two repos are INVALID_ARGUMENT {field: watch}.
	Watch    []string
	ViewHash *Hash // optional; verified against the revision's view when given (ViewHashOf)
	URL      string
	Summary  string
}

// AttestVersionRequest is POST /attestations: a result on a main version
// (post-merge check, 14.9). Version must resolve to "main@N" (an explicit
// seq; "main", drafts, legacy lines and git: are INVALID_ARGUMENT).
type AttestVersionRequest struct {
	Version  string // "main@1236"
	Check    string
	Status   AttestStatus
	Watch    []string
	ViewHash *Hash
	URL      string
	Summary  string
}

// DraftAttestationsRequest is GET /drafts/{id}/attestations.
type DraftAttestationsRequest struct {
	DraftID string
	Rev     int  // 0 = the current revision
	All     bool // every revision, newest first; Rev is then ignored
}

// VersionAttestationsRequest is GET /attestations?version=main@N.
type VersionAttestationsRequest struct {
	Version string // "main@N"
	Check   string // "" = every check
}

// Attestations records and lists verification evidence (14.6).
//
// Writes need op attest (OP_FORBIDDEN otherwise) and key paths covering
// every Watch entry (PATH_FORBIDDEN otherwise); all Watch entries must lie
// in one repo (INVALID_ARGUMENT otherwise), the row's repo. Each write is
// one transaction that inserts the row, one attestation.added event, one
// audit entry (action attestation.add) and the idempotency record. Created
// rows are never changed. If ViewHash is given and differs from ViewHashOf
// over Watch on the subject's content, the write fails with
// INVALID_ARGUMENT {field: view_hash} (no new error code, D44) and nothing
// is stored.
//
// Build keys (v0.4, D44 decision 5) are bound to one subject when issued: a
// draft revision, or a main version main@N (post-merge checks and bisect,
// 14.9). Besides op attest and Watch, the write must name that subject (the
// draft and revision for AttestDraft, the version for AttestVersion), else
// OP_FORBIDDEN.
type Attestations interface {
	// AttestDraft records evidence on a draft revision; BaseSeq is copied
	// from draft_revisions.base_seq of req.Rev. A merged, abandoned or
	// expired draft is DRAFT_CLOSED. Evidence on a revision older than the
	// current one is stored (record) and returned with Current = false.
	AttestDraft(ctx context.Context, c Caller, req AttestDraftRequest) (Attestation, error)

	// AttestVersion records evidence on main@N (subject_kind 2). N beyond
	// the main head is NOT_FOUND. Only CI evidence (SelfReported = false)
	// is used by the green line.
	AttestVersion(ctx context.Context, c Caller, req AttestVersionRequest) (Attestation, error)

	// DraftAttestations lists a draft's evidence, newest first. Readable by
	// whoever may read the draft (GetDraft's rule).
	DraftAttestations(ctx context.Context, c Caller, req DraftAttestationsRequest) ([]Attestation, error)

	// VersionAttestations lists the evidence on main@N, newest first, left
	// out when the key cannot read every Watch entry (as events, D38).
	VersionAttestations(ctx context.Context, c Caller, req VersionAttestationsRequest) ([]Attestation, error)
}

// PointerKind mirrors pointers.kind.
type PointerKind int16

const (
	PointerGreen PointerKind = 1 // only moves forward
	PointerTag   PointerKind = 2 // reserved: never moves
)

// Pointer is one pointers row as shown to callers.
type Pointer struct {
	Repo    string // name (not prefix) of the repo it belongs to
	Name    string // "main-green"
	Kind    PointerKind
	Ref     string // "main"
	Seq     int64
	MovedBy string
	// Attestations are the ids in pointers.reason the last move relied on,
	// one per required check.
	Attestations []string
	MovedAt      time.Time
}

// Pointers reads pointers (GET /pointers, op read). There is no write
// endpoint: only GreenJobs moves main-green, an admin cannot move it by hand
// either (D44 decision 6). ListPointers lists one main-green per repo whose
// green line has moved, ordered by repo; repo != "" (a repo name) keeps only
// that repo. Repos where the key can read no path are left out; asking for
// one by name is NOT_FOUND exactly as for a repo that does not exist, so the
// answer does not tell whether it exists. Before a repo's first move it has no entry, and resolving its
// green line (Reader.ResolveVersion, OpenDraft base) is NOT_FOUND with
// details {kind: "pointer", id: "main-green/<repo>"}, never a fallback to
// main (8.1).
type Pointers interface {
	ListPointers(ctx context.Context, c Caller, repo string) ([]Pointer, error)
}

// GreenCheck is one entry of green_checks in .hum/review.yaml (14.2, 7.10).
type GreenCheck struct {
	Name  string   // matches attestations.check_name
	Watch []string // absolute prefixes under the repo; the validity of a pass is computed on these
}

// ReviewConfig is the part of /<repo>/.hum/review.yaml v0.2 reads; it
// drives that repo's green line only.
type ReviewConfig struct {
	GreenChecks []GreenCheck
}

// ReviewConfigParser parses .hum/review.yaml. Errors are *Error with code
// INVALID_ARGUMENT and details *ConfigInvalidDetails, so a merge carrying a
// broken file is rejected with 400 like merge.yaml and policy.yaml. Pure
// function; called by Merger when the draft touches HumReviewFile, and by
// the green-advance job on the file at the main head.
type ReviewConfigParser interface {
	Parse(repo string, data []byte) (ReviewConfig, error)
}

// GreenJobs is the green-advance job (7.10). Only humd's loop calls it, on
// the concrete service type, after a new main attestation or a new main
// changeset. Each call runs in one transaction whose first statement renews
// lease "green-advance" for run.Holder; otherwise it rolls back and returns
// ErrGreenLeaseLost.
//
// Rule (7.10, 14.7), for every repo on its own (D44 decision 2): the
// required checks are the green_checks of /<repo>/.hum/review.yaml at the
// main head, and only that repo's evidence (attestations.repo_id) counts.
// For each check, a CI pass (status pass, self_reported false) on main@p is
// valid from p up to the version before the next changeset touching the
// check's configured Watch; a fail on a version ends validity before it.
// When the same check has several results on one version, the newest
// decides, and both rows stay (D44 decision 3). error and skipped results
// neither extend nor end validity. The repo's new green is the largest
// version in (its current green, main head] inside every check's valid
// range. When it is newer, that repo's pointers row is updated with CAS on
// pointers.version (created on the first move), reason lists the
// attestations relied on, and one ref.green_advanced event and one audit
// entry (action pointer.move, principal app:humd) are written per repo
// moved. A repo with no green check configured has no green line.
//
// Order of work (D44 decision 7): the retention job (6.13) must protect the
// version each repo's main-green points at before this job is switched on,
// so a version the green line can name is never pruned.
type GreenJobs interface {
	AdvanceGreen(ctx context.Context, run GreenRun) (GreenReport, error)
}

// GreenRun is what every GreenJobs call runs under (like RetentionRun).
type GreenRun struct {
	Holder   string
	Now      time.Time
	LeaseTTL time.Duration
}

// ErrGreenLeaseLost: the green-advance lease is held by another instance.
// Nothing changed. Plain sentinel, never reaches the API.
var ErrGreenLeaseLost = errors.New("core: green-advance lease lost")

// GreenReport says what one AdvanceGreen call did, one entry per repo with
// at least one green check, ordered by repo.
type GreenReport struct {
	Repos []GreenRepoReport
}

// GreenRepoReport is one repo's part of a GreenReport.
type GreenRepoReport struct {
	Repo   string
	From   int64 // the repo's main-green before the call; 0 when it did not exist
	To     int64 // after the call; equal to From when it did not move
	Moved  bool
	Checks int // required checks considered
	// Blocking names the required checks with no valid pass beyond From,
	// for logs and metrics.
	Blocking []string
}

// AttestationAddedData is the data of attestation.added. Filtered by Watch
// like every event (D38): not sent to a key that cannot read every entry.
type AttestationAddedData struct {
	AttestationID string
	Subject       AttestSubject
	Repo          string
	DraftID       string // "" for AttestRefSeq
	DraftRev      int
	Ref           string
	BaseSeq       int64
	Check         string
	Status        AttestStatus
	SelfReported  bool
	URL           string
	Watch         []string
}

// RefGreenAdvancedData is the data of ref.green_advanced (14.7, 15.2): one
// repo's green line moved. The event carries the repo's prefix, so it is
// delivered like other events of that repo (D38).
type RefGreenAdvancedData struct {
	Repo         string // repo name
	Pointer      string // "main-green"
	Ref          string // "main"
	FromSeq      int64  // 0 on the first move
	ToSeq        int64
	Attestations []string
}
